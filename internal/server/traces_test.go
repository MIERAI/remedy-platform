package server

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/source/traces"
)

// Traces are off without a traces: section; the section is checked; tempo / jaeger pick their backend.
func TestTracesConfig(t *testing.T) {
	c := &Config{}
	if c.tracesSource() != nil || c.checkTraces() != nil {
		t.Fatal("traces on without config")
	}
	for _, bad := range []TracesConfig{{Type: "zipkin", URL: "http://j:16686"}, {Type: "jaeger", URL: "file:///x"}, {Type: "tempo", URL: "http://t", Limit: 5000}} {
		c.Traces = &bad
		if c.checkTraces() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	c.Traces = &TracesConfig{Type: "tempo", URL: "http://tempo:3200"}
	if err := c.checkTraces(); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.tracesSource().B.(*traces.Tempo); !ok {
		t.Fatal("not tempo")
	}
	c.Traces.Type = "jaeger"
	if _, ok := c.tracesSource().B.(*traces.Jaeger); !ok {
		t.Fatal("not jaeger")
	}
}
