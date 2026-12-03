package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

func init() {
	register("rule", "规则: test(离线案例) / lint(校验规则)", runRule)
}

func runRule(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: remedy rule test [--rules DIR] [--cases DIR] | remedy rule lint [--rules DIR]")
	}
	switch args[0] {
	case "test":
		return ruleTest(args[1:], os.Stdout)
	case "lint":
		return ruleLint(args[1:], os.Stdout)
	}
	return fmt.Errorf("unknown rule subcommand %q (test | lint)", args[0])
}

func ruleLint(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("rule lint", flag.ContinueOnError)
	rules := fs.String("rules", "rules", "规则目录")
	if err := fs.Parse(args); err != nil {
		return err
	}
	set, err := rule.LoadDir(*rules)
	if err != nil {
		return err
	}
	problems := set.Lint()
	for _, p := range problems {
		fmt.Fprintln(out, "✗", p)
	}
	if len(problems) > 0 {
		return fmt.Errorf("%d 个问题", len(problems))
	}
	fmt.Fprintf(out, "%d 条规则, 没有问题\n", len(set.Rules))
	return nil
}

func ruleTest(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("rule test", flag.ContinueOnError)
	rules := fs.String("rules", "rules", "规则目录")
	cases := fs.String("cases", "testdata/cases", "案例目录(case/v1 JSON)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	set, err := rule.LoadDir(*rules)
	if err != nil {
		return err
	}
	cs, err := diagnose.LoadCases(*cases)
	if err != nil {
		return err
	}
	var results []diagnose.CaseResult
	failed := 0
	for _, c := range cs {
		r := diagnose.RunCase(context.Background(), set, c)
		results = append(results, r)
		want := "不命中"
		if c.Expect.Rule != "" {
			want = c.Expect.Rule
		}
		switch {
		case r.Err != nil:
			failed++
			fmt.Fprintf(out, "✗ %-40s 期望 %s: 出错: %v\n", c.ID, want, r.Err)
		case r.Failure != "":
			failed++
			fmt.Fprintf(out, "✗ %-40s %s\n", c.ID, r.Failure)
		default:
			fmt.Fprintf(out, "✓ %-40s %s\n", c.ID, want)
		}
	}
	problems := append(set.Lint(), diagnose.Coverage(set, results)...)
	for _, p := range problems {
		fmt.Fprintln(out, "✗", p)
	}
	fmt.Fprintf(out, "%d 条规则, %d 个案例: %d 通过, %d 失败; 覆盖/lint 问题 %d 个\n",
		len(set.Rules), len(cs), len(cs)-failed, failed, len(problems))
	if failed > 0 || len(problems) > 0 {
		return errors.New("rule test 失败")
	}
	return nil
}
