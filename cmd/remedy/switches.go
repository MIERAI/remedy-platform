package main

// remedy switches: the switch registry (architecture v2 step 6, design §7.5): every behaviour switch of remedy.yaml
// with its status (default / option / unverified), owner and, for unverified ones, the expiry date; counts per status.

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/MIERAI/remedy-platform/internal/server"
)

func init() {
	register("switches", "开关登记表: 每个行为开关的状态(default/option/unverified)、负责人、未验证开关的到期日和各状态数量", func(args []string) error {
		return runSwitches(os.Stdout, args)
	})
}

func runSwitches(out io.Writer, args []string) error {
	if len(args) > 0 {
		return errors.New("usage: remedy switches")
	}
	_, err := fmt.Fprint(out, server.SwitchTable())
	return err
}
