// Package host provides the shared HTTP boundary for independently mounted modules.
// It has no dependency on A2A or any native agent implementation.
package host

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const Version = "0.8.0"

type Route struct {
	Pattern string
	Handler http.Handler
	Public  bool
}
type Capability struct {
	ID        string   `json:"id"`
	Version   string   `json:"version"`
	Endpoints []string `json:"endpoints"`
}
type Module interface {
	Capability() Capability
	Routes() []Route
	Close(context.Context) error
}

// ActivityProvider lets host-level lifecycle operations avoid interrupting work.
type ActivityProvider interface{ ActiveOperations() int }

// Origin uses the actual HTTP authority so SSH local-port forwarding preserves
// Agent Card origins. Forwarded headers are deliberately not trusted.
func Origin(r *http.Request) (string, error) {
	authority := r.Host
	// HTTP clients may omit port 80. Preserve the original authority in the card.
	if !strings.Contains(authority, ":") || strings.HasSuffix(authority, "]") {
		authority += ":80"
	}
	h, port, err := net.SplitHostPort(authority)
	if err != nil || net.JoinHostPort(h, port) != authority || (h != "localhost" && net.ParseIP(h) == nil) {
		return "", fmt.Errorf("Host must be an IP address or localhost")
	}
	if p, err := strconv.ParseUint(port, 10, 16); err != nil || p == 0 {
		return "", fmt.Errorf("invalid Host port")
	}
	return "http://" + r.Host, nil
}

func identity(dir, name string) (string, error) {
	p := filepath.Join(dir, name)
	if b, err := os.ReadFile(p); err == nil {
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", fmt.Errorf("empty %s", p)
		}
		if err = os.Chmod(p, 0600); err != nil {
			return "", err
		}
		return v, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	v := hex.EncodeToString(b[:])
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(v + "\n")
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	return v, closeErr
}

func New(dir string, modules ...Module) (http.Handler, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	token, err := identity(dir, "token")
	if err != nil {
		return nil, err
	}
	id, err := identity(dir, "host-id")
	if err != nil {
		return nil, err
	}
	auth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="cuebo-server"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": Version})
	})
	capabilities := []Capability{}
	for _, m := range modules {
		capabilities = append(capabilities, m.Capability())
		for _, route := range m.Routes() {
			handler := route.Handler
			if !route.Public {
				handler = auth(handler)
			}
			mux.Handle(route.Pattern, handler)
		}
	}
	mux.Handle("GET /v1/capabilities", auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"hostId": id, "version": Version, "modules": capabilities})
	})))
	mux.Handle("GET /v1/status", auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active := 0
		for _, m := range modules {
			if p, ok := m.(ActivityProvider); ok {
				active += p.ActiveOperations()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"hostId": id, "version": Version, "pid": os.Getpid(), "activeOperations": active})
	})))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := Origin(r); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
		mux.ServeHTTP(w, r)
	}), nil
}
