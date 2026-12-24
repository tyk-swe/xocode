package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/handoff"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	titleContextChars = 6000
	titleMaxRunes     = 80
	titleTimeout      = 2 * time.Minute
)

const titlePrompt = `Name this coding agent thread so its user can find it in a thread list weeks later.
Reply with the title only, at most six words, without quotes or trailing punctuation.
Name the subject and the outcome the user wants. Leave out tools, models, process steps, and claims that the work is done.

%s`

type TitleTextGenerator interface {
	CanGenerate(instanceID domain.ProviderInstanceID) bool
	GenerateThreadTitle(ctx context.Context, instanceID domain.ProviderInstanceID, fallbackModel, prompt string) (string, error)
}

func (e *Threads) canGenerateTitle(instanceID domain.ProviderInstanceID) bool {
	if e.textGen != nil {
		return e.textGen.CanGenerate(instanceID)
	}
	_, ok := e.textGenerator(instanceID)
	return ok
}

func (e *Threads) textGenerator(instanceID domain.ProviderInstanceID) (provider.TextGenerator, bool) {
	adapter, ok := e.registry.Get(instanceID)
	if !ok {
		return nil, false
	}
	generator, ok := adapter.(provider.TextGenerator)
	return generator, ok
}

func (e *Threads) regenerateThreadTitle(ctx context.Context, cmd domain.ThreadTitleRegenerateCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadTitleRegenerate)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return e.policy.DecideThreadTitleRegenerate(proj, cmd, e.canGenerateTitle(proj.Thread.ProviderInstanceID), now)
	})
}

func (CommandPolicy) DecideThreadTitleRegenerate(
	proj domain.ThreadProjection,
	cmd domain.ThreadTitleRegenerateCommand,
	canGenerate bool,
	now time.Time,
) (CommandDecision, error) {
	if err := liveThread(proj); err != nil {
		return CommandDecision{}, err
	}
	instanceID := proj.Thread.ProviderInstanceID
	if !canGenerate {
		return CommandDecision{}, policyErr(ErrCapabilityUnsupported, cmd.CommandID, proj.Thread.ID, instanceID, "text_generation",
			fmt.Sprintf("provider %s cannot generate thread titles", instanceID))
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	b.addEffect(b.cmdID, titleRequest(proj.Thread))
	return b.result(), nil
}

func (CommandPolicy) DecideThreadTitleGenerated(
	proj domain.ThreadProjection,
	cmd domain.ThreadTitleGeneratedCommand,
	now time.Time,
) (CommandDecision, error) {
	if err := liveThread(proj); err != nil {
		return CommandDecision{}, err
	}
	b := newThreadChange(proj, cmd.CommandID, now)
	if proj.Thread.Title != cmd.Replaces || proj.Thread.Title == cmd.Title {
		return b.result(), nil
	}
	return b.threadEvent("thread.title", domain.EventThreadTitleGenerated, ThreadTitleGeneratedPayload{Title: cmd.Title})
}

func titleRequest(thread domain.AppThread) domain.OutboxEffectRequest {
	return domain.OutboxEffectRequest{Type: domain.EffectThreadTitleGenerate, Title: thread.Title}
}

func queueFirstTitle(change *threadChange) {
	if !change.proj.Thread.GenerateTitle {
		return
	}
	completed := 0
	for _, run := range change.proj.Runs {
		if run.Status == domain.RunStatusCompleted {
			completed++
		}
	}
	if completed == 1 {
		change.addEffect(change.cmdID, titleRequest(change.proj.Thread))
	}
}

func (w *Threads) handleThreadTitleGenerate(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil || proj.Thread.Title != eff.Request.Title {
		return err
	}
	if !w.canGenerateTitle(proj.Thread.ProviderInstanceID) {
		return nil
	}
	title, genErr := w.generateThreadTitle(ctx, proj)
	if genErr != nil {
		return genErr
	}
	cmd := domain.ThreadTitleGeneratedCommand{
		BaseCommand: domain.BaseCommand{
			CommandID: domain.CommandID("cmd_title_" + string(eff.ID)),
			ThreadID:  eff.ThreadID,
			Type:      domain.CmdThreadTitleGenerated,
		},
		Title:    title,
		Replaces: eff.Request.Title,
	}
	_, decideErr := w.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return w.policy.DecideThreadTitleGenerated(proj, cmd, now)
	})
	return decideErr
}

func (w *Threads) generateThreadTitle(ctx context.Context, proj domain.ThreadProjection) (string, error) {
	genCtx, cancel := context.WithTimeout(ctx, titleTimeout)
	defer cancel()
	prompt := fmt.Sprintf(titlePrompt, handoff.BuildHandoff(&proj, titleContextChars).SummaryText)
	var (
		reply string
		err   error
	)
	if w.textGen != nil {
		reply, err = w.textGen.GenerateThreadTitle(genCtx, proj.Thread.ProviderInstanceID, proj.Thread.ModelSelection.Model, prompt)
	} else {
		generator, ok := w.textGenerator(proj.Thread.ProviderInstanceID)
		if !ok {
			return "", errors.New("generate thread title: provider does not support text generation")
		}
		reply, err = generator.GenerateText(genCtx, provider.TextRequest{
			Prompt: prompt,
			Model:  proj.Thread.ModelSelection.Model,
		})
	}
	if err != nil {
		return "", fmt.Errorf("generate thread title: %w", err)
	}
	title := cleanTitle(reply)
	if title == "" {
		return "", errors.New("generate thread title: the provider replied without a title")
	}
	return title, nil
}

func cleanTitle(reply string) string {
	firstLine, _, _ := strings.Cut(strings.TrimSpace(reply), "\n")
	title := strings.TrimRight(strings.Join(strings.Fields(strings.Trim(firstLine, "\"`*# ")), " "), ".!?,;:")
	runes := []rune(title)
	return strings.TrimSpace(string(runes[:min(len(runes), titleMaxRunes)]))
}
