package main

import "testing"

func TestAdapterFor(t *testing.T) {
	for in, want := range map[string]string{"": "ollama-model.py", "ollama": "ollama-model.py", "openai": "openai-model.py"} {
		if got, err := adapterFor(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	if _, err := adapterFor("vllm"); err == nil {
		t.Error("an unknown backend must be refused")
	}
	t.Setenv("ZOO_MODEL_BACKEND", "openai")
	if modelAdapter() != "openai-model.py" {
		t.Error(modelAdapter())
	}
}
