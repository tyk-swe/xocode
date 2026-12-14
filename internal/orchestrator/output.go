package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const maxOutputSchemaBytes = 32000

func compileOutputSchema(schema map[string]any) (*jsonschema.Schema, error) {
	const resource = "urn:xocode:output"
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	if err := compiler.AddResource(resource, schema); err != nil {
		return nil, err
	}
	return compiler.Compile(resource)
}

func validateOutputRequest(text string, schema map[string]any, caps domain.ProviderCapabilities) error {
	if schema == nil {
		return nil
	}
	if !caps.Tools.SupportsMCPTools {
		return fmt.Errorf("%w: the provider cannot call xo_submit_output", ErrCapabilityUnsupported)
	}
	if strings.TrimSpace(text) == "" || !acceptsContext(text) {
		return fmt.Errorf("%w: outputSchema needs an ordinary message, not an empty prompt or a slash command", ErrCommandRejected)
	}
	raw, err := json.Marshal(schema)
	if err != nil || len(raw) > maxOutputSchemaBytes {
		return fmt.Errorf("%w: outputSchema must be JSON of at most %d bytes", ErrCommandRejected, maxOutputSchemaBytes)
	}
	if _, err := compileOutputSchema(schema); err != nil {
		return fmt.Errorf("%w: invalid outputSchema: %v", ErrCommandRejected, err)
	}
	return nil
}

func outputInstructions(run domain.Run) (provider.AppContextNote, error) {
	raw, err := json.Marshal(run.OutputSchema)
	if err != nil {
		return provider.AppContextNote{}, err
	}
	return provider.AppContextNote{Key: "output_schema", Text: fmt.Sprintf("Return the result of this turn with xo_submit_output. Set json to JSON text matching this schema. If the tool rejects your submission, correct it and submit again.\n%s", raw)}, nil
}

func (e *Runs) SubmitValidatedRunOutput(ctx context.Context, threadID domain.ThreadID, rawJSON string) (domain.RunID, error) {
	parsed, err := domain.DecodeJSONWithNumbers[any]([]byte(rawJSON))
	if err != nil {
		return "", fmt.Errorf("%w: invalid JSON: %v", ErrCommandRejected, err)
	}
	scope := commandScope{BaseCommand: domain.NewBaseCommand(threadID, domain.CmdRunOutputSubmit)}
	result, err := execute(ctx, e.commandExecutor, scope, func(state *commandState) (domain.RunID, error) {
		active := e.policy.ActiveRun(state.target.proj)
		if active == nil {
			return "", fmt.Errorf("%w: no active run on thread %s", ErrCommandRejected, threadID)
		}
		return active.ID, e.policy.DecideRunOutputSubmit(state.target, domain.RunOutputSubmitCommand{RunID: active.ID, Value: parsed})
	})
	return result.value, err
}

func (e *Runs) handleRunOutputSubmit(ctx context.Context, cmd domain.RunOutputSubmitCommand) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.ThreadID, cmd.CommandID, domain.CmdRunOutputSubmit, func(change *threadChange) error {
		return e.policy.DecideRunOutputSubmit(change, cmd)
	})
}

func (p CommandPolicy) DecideRunOutputSubmit(change *threadChange, cmd domain.RunOutputSubmitCommand) error {
	active := p.ActiveRun(change.proj)
	if active == nil || active.ID != cmd.RunID {
		return fmt.Errorf("%w: only the active run can submit output", ErrCommandRejected)
	}
	if active.Output != nil {
		if reflect.DeepEqual(active.Output.Value, cmd.Value) {
			return nil
		}
		return fmt.Errorf("%w: output already submitted for run %s", ErrCommandRejected, active.ID)
	}
	if active.OutputSchema != nil {
		resolved, err := compileOutputSchema(active.OutputSchema)
		if err != nil {
			return fmt.Errorf("%w: invalid outputSchema: %v", ErrCommandRejected, err)
		}
		if err := resolved.Validate(cmd.Value); err != nil {
			return fmt.Errorf("%w: output does not match schema: %v", ErrCommandRejected, err)
		}
	}
	return change.emit(domain.EventRunOutputSubmitted, RunOutputSubmittedPayload{
		RunID: cmd.RunID,
		Output: domain.RunOutput{
			Value:       cmd.Value,
			SubmittedAt: change.now,
		},
	}, &cmd.RunID, nil)
}
