package main

// remedy pr: the human side of local-git PRs (internal/forge/localgit) — list, read, merge, close,
// edit. Local repositories only; GitHub PRs are handled on GitHub.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
)

func init() {
	register("pr", "本地仓库的提案 PR: list|show|merge|close|edit", func(args []string) error {
		return runPR(context.Background(), os.Stdout, args)
	})
}

const prUsage = `usage:
  remedy pr list  <repo>
  remedy pr show  <repo> <branch>
  remedy pr merge <repo> <branch>
  remedy pr close <repo> <branch> <理由>
  remedy pr edit  <repo> <branch> <file> <new-content-file|->   (人填写 待确认 之后再合并)`

func runPR(ctx context.Context, out io.Writer, args []string) error {
	if len(args) < 2 {
		return errors.New(prUsage)
	}
	repo, err := filepath.Abs(args[1])
	if err != nil {
		return err
	}
	f := localgit.New()
	need := func(n int) error {
		if len(args) < n {
			return errors.New(prUsage)
		}
		return nil
	}
	switch args[0] {
	case "list":
		prs, err := f.List(ctx, repo)
		if err != nil {
			return err
		}
		if len(prs) == 0 {
			fmt.Fprintln(out, "(没有 PR)")
		}
		for _, pr := range prs {
			m, err := f.Show(ctx, repo, pr.ID)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "%-7s %s  %s\n", pr.State, pr.Branch, m.Title)
		}
		return nil
	case "show":
		if err := need(3); err != nil {
			return err
		}
		m, err := f.Show(ctx, repo, args[2])
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "%s\n状态: %s  分支: %s  创建: %s\n", m.Title, m.State, m.Branch, m.CreatedAt.Format("2006-01-02 15:04 MST"))
		if m.Reason != "" {
			fmt.Fprintf(out, "理由: %s\n", m.Reason)
		}
		fmt.Fprintf(out, "\n%s\n", m.Body)
		for _, c := range m.Comments {
			fmt.Fprintf(out, "--- 评论 %s\n%s\n", c.At.Format("2006-01-02 15:04 MST"), c.Body)
		}
		return nil
	case "merge":
		if err := need(3); err != nil {
			return err
		}
		if err := f.Merge(ctx, repo, args[2]); err != nil {
			return err
		}
		fmt.Fprintf(out, "已合并 %s\n", args[2])
		return nil
	case "close":
		if err := need(4); err != nil {
			return err
		}
		reason := strings.TrimSpace(strings.Join(args[3:], " "))
		if reason == "" {
			return errors.New("关闭时请写明理由(会记入拒绝记忆)")
		}
		if err := f.Close(ctx, repo, args[2], reason); err != nil {
			return err
		}
		fmt.Fprintf(out, "已关闭 %s\n", args[2])
		return nil
	case "edit":
		if err := need(5); err != nil {
			return err
		}
		var b []byte
		if args[4] == "-" {
			b, err = io.ReadAll(os.Stdin)
		} else {
			b, err = os.ReadFile(args[4])
		}
		if err != nil {
			return err
		}
		if err := f.Edit(ctx, repo, args[2], args[3], string(b)); err != nil {
			return err
		}
		fmt.Fprintf(out, "已在 %s 上修改 %s\n", args[2], args[3])
		return nil
	default:
		return errors.New(prUsage)
	}
}
