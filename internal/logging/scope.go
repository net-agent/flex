package logging

// Scope identifies the layer a node record belongs to. Switcher records may
// omit it; node records always carry it so link, control and stream events
// remain distinguishable even when their module names overlap.
type Scope string

const (
	ScopeSession Scope = "session"
	ScopeLink    Scope = "link"
	ScopeControl Scope = "control"
	ScopeStream  Scope = "stream"
)
