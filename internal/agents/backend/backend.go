// Package backend contains native agent transports. Its types never cross the A2A boundary.
package backend

import (
	"context"
	"github.com/cuebo/cuebo-server/internal/apptools"
)

type File struct {
	Name      string
	MediaType string
	Path      string
}

type Request struct {
	ForkFrom       string
	Revision       string
	Instruction    string
	AppTools       *apptools.Broker
	AppToolSession string
	SessionID      string
	Model          string
	MessageID      string
	Text           string
	Files          []File
	OutputDir      string
}

type Question struct {
	Prompt string
	// Approval questions accept approve, approve-session, or deny.
	Approval         bool
	AuthorizationURL string
	InputID          string
	Schema           map[string]any
}

type Sink interface {
	Session(string) error
	Text(string) error
	ReplaceText(string) error
	Status(string) error
	Ask(context.Context, Question) (string, error)
}

type Backend interface {
	Run(context.Context, Request, Sink) error
	Close() error
}
