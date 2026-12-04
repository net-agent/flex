package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type captureBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *captureBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *captureBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func records(t *testing.T, out *captureBuffer) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}
		recs = append(recs, rec)
	}
	return recs
}

func TestField(t *testing.T) {
	if got := Field("abc"); got != "abc" {
		t.Fatalf("Field(abc) = %q", got)
	}
	if got := Field(""); got != "" {
		t.Fatalf("Field(\"\") = %q", got)
	}
	if got := Field("a\nb\tc"); got != "a?b?c" {
		t.Fatalf("control chars not replaced: %q", got)
	}
	long := strings.Repeat("a", 200)
	got := Field(long)
	if len(got) > 64+len("…") || !strings.HasSuffix(got, "…") {
		t.Fatalf("long field not truncated: len=%d suffix=%q", len(got), got[len(got)-3:])
	}
	got = Field(strings.Repeat("中", 100))
	if len(got) > 64+len("…") || !strings.HasSuffix(got, "…") {
		t.Fatalf("multibyte field not truncated on rune boundary: len=%d", len(got))
	}
}

func TestGate(t *testing.T) {
	var g Gate
	t0 := time.Unix(1700000000, 0)

	ok, suppressed := g.Allow(t0, time.Minute)
	if !ok || suppressed != 0 {
		t.Fatalf("first event = (%v,%d), want (true,0)", ok, suppressed)
	}
	for i := 0; i < 3; i++ {
		ok, suppressed = g.Allow(t0.Add(time.Duration(i+1)*time.Second), time.Minute)
		if ok || suppressed != 0 {
			t.Fatalf("suppressed event = (%v,%d), want (false,0)", ok, suppressed)
		}
	}
	ok, suppressed = g.Allow(t0.Add(time.Minute), time.Minute)
	if !ok || suppressed != 3 {
		t.Fatalf("after window = (%v,%d), want (true,3)", ok, suppressed)
	}
	ok, suppressed = g.Allow(t0.Add(time.Minute+time.Second), 0)
	if !ok || suppressed != 0 {
		t.Fatalf("disabled gate = (%v,%d), want (true,0)", ok, suppressed)
	}
}

func TestKeyedSampler(t *testing.T) {
	s := NewKeyedSampler(1, 1, 16, time.Minute)
	t0 := time.Unix(1700000000, 0)

	ok, suppressed := s.Allow("a", t0)
	if !ok || suppressed != 0 {
		t.Fatalf("first event = (%v,%d)", ok, suppressed)
	}
	ok, _ = s.Allow("a", t0.Add(100*time.Millisecond))
	if ok {
		t.Fatal("burst must be exhausted")
	}
	ok, suppressed = s.Allow("a", t0.Add(time.Second))
	if !ok || suppressed != 1 {
		t.Fatalf("after refill = (%v,%d), want (true,1)", ok, suppressed)
	}
	if ok, _ := s.Allow("b", t0); !ok {
		t.Fatal("a different key must have its own bucket")
	}
}

func TestKeyedSamplerTTL(t *testing.T) {
	s := NewKeyedSampler(1, 1, 2, 10*time.Millisecond)
	t0 := time.Unix(1700000000, 0)
	s.Allow("a", t0)
	s.Allow("b", t0)
	s.Allow("c", t0) // evicts one of a/b
	if len(s.entries) > 2 {
		t.Fatalf("sampler exceeded max entries: %d", len(s.entries))
	}
	s.Allow("d", t0.Add(time.Minute))
	if _, ok := s.entries["a"]; ok {
		t.Fatal("expired entry a should have been swept")
	}
}

func TestModuleLoggerLevelVar(t *testing.T) {
	var out captureBuffer
	base := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	lv := NewLevelVar(slog.LevelInfo)
	logger := NewModuleLogger(base, lv, "dyn")

	logger.Event(slog.LevelDebug, "hidden_event", "hidden")
	if strings.Contains(out.String(), "hidden_event") {
		t.Fatal("debug event passed an Info module level")
	}

	lv.Set(slog.LevelDebug)
	logger.Event(slog.LevelDebug, "shown_event", "shown")

	recs := records(t, &out)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	if recs[0]["event"] != "shown_event" || recs[0]["module"] != "dyn" {
		t.Fatalf("unexpected record: %#v", recs[0])
	}
}

func TestEventRespectsBaseLevel(t *testing.T) {
	var out captureBuffer
	base := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelWarn}))
	lv := NewLevelVar(slog.LevelDebug)
	logger := NewModuleLogger(base, lv, "mod")
	logger.Event(slog.LevelInfo, "info_event", "info")
	if out.String() != "" {
		t.Fatalf("base handler level must still apply: %q", out.String())
	}
}

func TestWithPreservesModuleAndEvent(t *testing.T) {
	var out captureBuffer
	base := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logger := NewModuleLogger(base, NewLevelVar(slog.LevelDebug), "mod").With("component", "node")
	logger.Event(slog.LevelInfo, "ev", "msg", "k", "v")
	recs := records(t, &out)
	if len(recs) != 1 {
		t.Fatalf("records = %d", len(recs))
	}
	if recs[0]["module"] != "mod" || recs[0]["component"] != "node" || recs[0]["event"] != "ev" {
		t.Fatalf("base attrs lost: %#v", recs[0])
	}
}
