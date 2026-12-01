package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

const requestPollInterval = 250 * time.Millisecond

func everyThread(domain.ThreadShell) bool { return true }

func threadAndSubagents(threadID domain.ThreadID) func(domain.ThreadShell) bool {
	return func(shell domain.ThreadShell) bool {
		parent, relationship := shell.Lineage.ParentThreadID, shell.Lineage.RelationshipToParent
		return shell.ID == threadID || parent != nil && *parent == threadID &&
			relationship != nil && *relationship == domain.ThreadRelationshipSubagent
	}
}

func (s *rootState) watchRequests(
	ctx context.Context,
	a *app.App,
	out io.Writer,
	relevant func(domain.ThreadShell) bool,
) (stop func()) {
	invocation := s.invocation()
	watchCtx, cancel := context.WithCancel(ctx)
	var watching sync.WaitGroup
	watching.Go(func() {
		ticker := time.NewTicker(requestPollInterval)
		defer ticker.Stop()
		announced := map[domain.RuntimeRequestID]bool{}
		for {
			for _, request := range pendingRequests(watchCtx, a, relevant, announced) {
				if !announced[request.ID] {
					announced[request.ID] = true
					fmt.Fprint(out, describeRequest(invocation, request))
				}
			}
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	return func() {
		cancel()
		watching.Wait()
	}
}

func pendingRequests(
	ctx context.Context,
	a *app.App,
	relevant func(domain.ThreadShell) bool,
	announced map[domain.RuntimeRequestID]bool,
) []domain.RuntimeRequest {
	shells, err := a.Engine().ListThreadShells(ctx, store.ThreadListFilter{IncludeSubagents: true})
	if err != nil {
		return nil
	}
	var pending []domain.RuntimeRequest
	for _, shell := range shells {
		if shell.PendingRuntimeRequest == nil || announced[shell.PendingRuntimeRequest.ID] || !relevant(shell) {
			continue
		}
		proj, ok, err := a.Engine().GetThreadProjection(ctx, shell.ID)
		if err != nil || !ok {
			continue
		}
		for _, request := range proj.RuntimeRequests {
			if request.Status == domain.RuntimeRequestPending {
				pending = append(pending, request)
			}
		}
	}
	return pending
}

func (s *rootState) invocation() string {
	home, err := s.effectiveHomeDir()
	if err != nil {
		return "xocode"
	}
	if absolute, err := filepath.Abs(home); err == nil {
		home = absolute
	}
	if userHome, err := os.UserHomeDir(); err == nil && home == filepath.Join(userHome, config.DefaultDirName) {
		return "xocode"
	}
	return "xocode --home " + shellQuote(home)
}

func describeRequest(invocation string, request domain.RuntimeRequest) string {
	var b strings.Builder
	target := fmt.Sprintf("%s %s", request.ThreadID, request.ID)
	wanted := "approval"
	if len(request.Questions) > 0 {
		wanted = "an answer"
	}
	fmt.Fprintf(&b, "Waiting for %s on thread %s (request %s)\n", wanted, request.ThreadID, request.ID)
	for _, detail := range []string{request.Prompt, request.Reason} {
		if detail != "" {
			fmt.Fprintf(&b, "  %s\n", strings.ReplaceAll(detail, "\n", "\n  "))
		}
	}
	if len(request.Questions) > 0 {
		answers := make([]string, 0, len(request.Questions))
		for _, question := range request.Questions {
			fmt.Fprintf(&b, "  %s: %s\n", question.ID, question.Question)
			for _, option := range question.Options {
				fmt.Fprintf(&b, "    - %s\n", cmp.Or(option.Value, option.Label))
			}
			answers = append(answers, "--answer "+shellQuote(question.ID+"=<value>"))
		}
		fmt.Fprintf(&b, "  %s thread answer %s %s\n", invocation, target, strings.Join(answers, " "))
		return printable(b.String())
	}
	decisions := []domain.ApprovalDecision{domain.ApprovalAccept, domain.ApprovalDecline}
	if len(request.Options) > 0 {
		decisions = make([]domain.ApprovalDecision, 0, len(request.Options))
		for _, option := range request.Options {
			decisions = append(decisions, option.Decision)
		}
	}
	for _, decision := range decisions {
		fmt.Fprintf(&b, "  %s thread approve %s --decision %s\n", invocation, target, decision)
	}
	return printable(b.String())
}

func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || unicode.IsPrint(r) {
			return r
		}
		return unicode.ReplacementChar
	}, text)
}

func shellQuote(value string) string {
	plain := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("/._-=:@%+,", r)
	}
	if value != "" && strings.IndexFunc(value, func(r rune) bool { return !plain(r) }) < 0 {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
