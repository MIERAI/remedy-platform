package main

import (
	"fmt"
	"os"
)

// modelAdapter: the model command file (under eval/) for the zoo's backend, @ADAPTER@ in the config templates.
// ZOO_MODEL_BACKEND: ollama (default; ollama-model.py, OLLAMA_URL) or openai (openai-model.py, OPENAI_URL: llama-server,
// vLLM, ...). The URL and the other settings of the adapter come from the runner's environment.
func modelAdapter() string {
	if a, err := adapterFor(os.Getenv("ZOO_MODEL_BACKEND")); err == nil {
		return a
	}
	return "ollama-model.py" // unknown values are refused at start (checkBackend)
}

func adapterFor(backend string) (string, error) {
	switch backend {
	case "", "ollama":
		return "ollama-model.py", nil
	case "openai":
		return "openai-model.py", nil
	}
	return "", fmt.Errorf("ZOO_MODEL_BACKEND=%q: want ollama or openai", backend)
}
