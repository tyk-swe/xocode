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

func (e *Engine) textGenerator(instanceID domain.ProviderInstanceID) (provider.TextGenerator, bool) {
	adapter, ok := e.registry.Get(instanceID)
	if !ok {
		return nil, false
	}
	generator, ok := adapter.(provider.TextGenerator)
	return generator, ok
}

func (e *Engine) regenerateThreadTitle(ctx context.Context, cmd domain.ThreadTitleRegenerateCommand) (domain.CommandReceipt, error) {
	cmd.BaseCommand = normalizedBase(cmd.BaseCommand, domain.CmdThreadTitleRegenerate)
	return e.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		_, canGenerate := e.textGenerator(proj.Thread.ProviderInstanceID)
		return e.policy.DecideThreadTitleRegenerate(proj, cmd, canGenerate, now)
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
	b := newDecisionBuilder(proj, cmd.CommandID, now)
	b.addEffect("title.generate", titleRequest(proj.Thread))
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
	b := newDecisionBuilder(proj, cmd.CommandID, now)
	if proj.Thread.Title != cmd.Replaces || proj.Thread.Title == cmd.Title {
		return b.result(), nil
	}
	if err := b.emit("thread.title", domain.EventThreadTitleGenerated, ThreadTitleGeneratedPayload{Title: cmd.Title}, nil, nil); err != nil {
		return CommandDecision{}, err
	}
	return b.result(), nil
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
		change.addEffect(domain.NewCommandID(), titleRequest(change.proj.Thread))
	}
}

func (w *EffectWorker) handleThreadTitleGenerate(ctx context.Context, eff domain.OutboxEffect) error {
	proj, ok, err := w.engine.GetThreadProjection(ctx, eff.ThreadID)
	if err != nil || !ok || proj.Thread.DeletedAt != nil || proj.Thread.Title != eff.Request.Title {
		return err
	}
	generator, ok := w.engine.textGenerator(proj.Thread.ProviderInstanceID)
	if !ok {
		return nil
	}
	title, genErr := generateThreadTitle(ctx, generator, proj)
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
	_, decideErr := w.engine.decideThread(ctx, cmd.BaseCommand, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return w.engine.policy.DecideThreadTitleGenerated(proj, cmd, now)
	})
	return decideErr
}

func generateThreadTitle(ctx context.Context, generator provider.TextGenerator, proj domain.ThreadProjection) (string, error) {
	genCtx, cancel := context.WithTimeout(ctx, titleTimeout)
	defer cancel()
	reply, err := generator.GenerateText(genCtx, provider.TextRequest{
		Prompt: fmt.Sprintf(titlePrompt, handoff.BuildHandoff(&proj, titleContextChars).SummaryText),
		Model:  proj.Thread.ModelSelection.Model,
	})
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
