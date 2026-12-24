// Package backend contains native agent transports. Its types never cross the A2A boundary.
package backend

import "context"

type Request struct {
	SessionID string
	MessageID string
	Text      string
}

type Question struct {
	Prompt string
	// Approval questions accept approve, approve-session, or deny.
	Approval bool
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
