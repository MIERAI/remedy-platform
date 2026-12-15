package main

// remedy policy show: the safety policy in force (architecture v2 A3): every item of safety_policy with its value —
// set there, mapped from its old key, or the default — the rules without a parameter, and the policy's digest.

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/MIERAI/remedy-platform/internal/server"
)

func init() {
	register("policy", "安全策略: show [--config remedy.yaml](生效中的 safety_policy、没有参数的规则、摘要)", func(args []string) error {
		return runPolicy(os.Stdout, args)
	})
}

func runPolicy(out io.Writer, args []string) error {
	if len(args) == 0 || args[0] != "show" {
		return errors.New("usage: remedy policy show [--config remedy.yaml]")
	}
	fs := flag.NewFlagSet("policy show", flag.ContinueOnError)
	cfg := fs.String("config", "remedy.yaml", "配置文件")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	c, err := server.LoadConfig(*cfg)
	if err != nil {
		return err
	}
	text, digest, err := c.EffectivePolicy()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "# effective safety policy, digest %s\n%s", digest, text)
	return nil
}
