package backend

// Progress contains only native events intended for client display. Encrypted
// reasoning and provider-private envelopes are never reconstructed or exposed.
type Progress struct {
	Seq    int64  `json:"seq,omitempty"`
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Text   string `json:"text,omitempty"`
	Input  string `json:"input,omitempty"`
	Output string `json:"output,omitempty"`
	Append bool   `json:"append,omitempty"`
	Failed bool   `json:"failed,omitempty"`
}
type ProgressSink interface{ Progress(Progress) error }

func emitProgress(sink Sink, event Progress) error {
	if receiver, ok := sink.(ProgressSink); ok {
		return receiver.Progress(event)
	}
	return nil
}
