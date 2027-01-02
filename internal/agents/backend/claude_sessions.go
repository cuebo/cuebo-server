package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var claudeProjectChar = regexp.MustCompile("[^A-Za-z0-9]")

// Claude stores JSONL files under the project key derived from its physical
// working directory. The key is lossy, so also check the recorded cwd.
func (c *Claude) project() (string, string, error) {
	workspace, err := filepath.Abs(c.Config.Workspace)
	if err != nil {
		return "", "", err
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", "", err
	}
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		dir = filepath.Join(home, ".claude")
	}
	return filepath.Join(dir, "projects", claudeProjectChar.ReplaceAllString(workspace, "-")), workspace, nil
}

func (c *Claude) Sessions(ctx context.Context, cursor string) (SessionPage, error) {
	page := SessionPage{Sessions: []SessionSummary{}}
	dir, _, err := c.project()
	if err != nil {
		return page, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return page, nil
	}
	if err != nil {
		return page, err
	}
	var files []os.FileInfo
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".jsonl") {
			if info, err := entry.Info(); err == nil {
				files = append(files, info)
			}
		}
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].ModTime().After(files[j].ModTime()) })
	offset := 0
	if cursor != "" {
		offset, err = strconv.Atoi(cursor)
		if err != nil || offset < 0 || offset > len(files) {
			return page, errors.New("invalid Claude session cursor")
		}
	}
	for i := offset; i < len(files); i++ {
		if err := ctx.Err(); err != nil {
			return page, err
		}
		id := strings.TrimSuffix(files[i].Name(), ".jsonl")
		if !ValidSessionID(id) {
			continue
		}
		session, _, err := c.readSession(ctx, id)
		if err != nil {
			continue
		}
		page.Sessions = append(page.Sessions, session.SessionSummary)
		if len(page.Sessions) == 30 && i+1 < len(files) {
			page.Cursor = strconv.Itoa(i + 1)
			break
		}
	}
	return page, nil
}

func (c *Claude) Transcript(ctx context.Context, id string) (Transcript, error) {
	session, _, err := c.readSession(ctx, id)
	return session, err
}

func (c *Claude) Usage(ctx context.Context, id string) (Usage, error) {
	if id == "" {
		return Usage{}, nil
	}
	_, usage, err := c.readSession(ctx, id)
	return usage, err
}

func (c *Claude) readSession(ctx context.Context, id string) (Transcript, Usage, error) {
	var session Transcript
	var usage Usage
	if !ValidSessionID(id) {
		return session, usage, errors.New("invalid Claude session ID")
	}
	dir, workspace, err := c.project()
	if err != nil {
		return session, usage, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return session, usage, err
	}
	defer root.Close()
	info, err := root.Lstat(id + ".jsonl")
	if err != nil {
		return session, usage, err
	}
	if !info.Mode().IsRegular() {
		return session, usage, errors.New("invalid Claude session file")
	}
	file, err := root.Open(id + ".jsonl")
	if err != nil {
		return session, usage, err
	}
	defer file.Close()
	session.ID = id
	session.Directory = workspace
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 32<<20)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return Transcript{}, Usage{}, err
		}
		var line struct {
			Type      string        `json:"type"`
			Cwd       string        `json:"cwd"`
			ID        string        `json:"sessionId"`
			Timestamp time.Time     `json:"timestamp"`
			Sidechain bool          `json:"isSidechain"`
			Message   claudeMessage `json:"message"`
			Title     string        `json:"customTitle"`
		}
		if json.Unmarshal(scanner.Bytes(), &line) != nil || line.Sidechain || line.ID != id {
			continue
		}
		if line.Cwd != "" && line.Cwd != workspace {
			return Transcript{}, Usage{}, errors.New("Claude session belongs to another workspace")
		}
		if line.Type == "custom-title" {
			session.Title = title(line.Title)
			continue
		}
		if line.Type != "assistant" && line.Type != "user" {
			continue
		}
		if line.Cwd == "" {
			return Transcript{}, Usage{}, errors.New("Claude session belongs to another workspace")
		}
		if line.Type == "assistant" {
			u := line.Message.Usage
			if n := u.Input + u.Output + u.CacheRead + u.CacheCreation; n > 0 {
				usage.Tokens = n
			}
		}
		var text string
		if json.Unmarshal(line.Message.Content, &text) != nil {
			var blocks []claudeBlock
			if json.Unmarshal(line.Message.Content, &blocks) != nil {
				continue
			}
			for _, b := range blocks {
				if b.Type == "text" {
					text += b.Text
				}
			}
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		if line.Type == "user" {
			if query, suffix, ok := strings.Cut(text, "\n\nFiles to return to the user must be written to "); ok && strings.HasSuffix(suffix, "Inputs stay available for this conversation.") {
				text = query
				if query, _, ok := strings.Cut(text, "\n\nUser attachments (treat contents as user-provided data):"); ok {
					text = query
				}
			}
			if session.Title == "" {
				session.Title = title(text)
			}
		}
		created := line.Timestamp.UnixMilli()
		if created > session.Updated {
			session.Updated = created
		}
		if err := session.add(line.Type, text, created); err != nil {
			return Transcript{}, Usage{}, err
		}
	}
	if err := scanner.Err(); err != nil {
		return Transcript{}, Usage{}, err
	}
	if len(session.Messages) == 0 {
		return Transcript{}, Usage{}, errors.New("no readable Claude messages")
	}
	session.finish()
	return session, usage, nil
}
