// Command remedy-fixer-slo-platform: the SLO-definition fixer plugin (plugin/v1 over stdin/stdout). It lands
// the definition side of an SLI gap in an slo-platform app.yaml; see internal/fixer/sloplatform.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/sloplatform"
)

func main() {
	os.Exit(run(os.Stdin, os.Stdout))
}

func run(in io.Reader, out io.Writer) int {
	var req contract.PluginRequest
	resp := contract.PluginResponse{Schema: contract.SchemaPlugin}
	if err := json.NewDecoder(io.LimitReader(in, 8<<20)).Decode(&req); err != nil {
		resp.Error = fmt.Sprintf("invalid request: %v", err)
	} else {
		resp = sloplatform.Handle(req)
	}
	if err := json.NewEncoder(out).Encode(resp); err != nil {
		return 1
	}
	if !resp.OK {
		return 1
	}
	return 0
}
