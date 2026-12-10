package main

import "encoding/json"

func yamlJSON(v any) (string, error) {
	b, err := json.MarshalIndent(v, "", " ")
	return string(b), err
}
