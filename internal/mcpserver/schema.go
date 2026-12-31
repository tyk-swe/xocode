package mcpserver

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	validator "github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

type toolContract struct {
	input  *jsonschema.Schema
	output *jsonschema.Schema
	check  *validator.Schema
}

var toolContracts = sync.OnceValues(func() (map[string]toolContract, error) {
	var b toolkitBuilder
	b.buildAll()
	contracts := make(map[string]toolContract, len(b.tools))
	for _, t := range b.tools {
		contract, err := t.contract(toolSupportsPeerForwarding(t.Name, t.threadOnly))
		if err != nil {
			return nil, fmt.Errorf("MCP tool %s: %w", t.Name, err)
		}
		contracts[t.Name] = contract
	}
	return contracts, nil
})

func contractFor[In, Out any](forwardable bool) (toolContract, error) {
	input, err := jsonschema.For[In](nil)
	if err != nil {
		return toolContract{}, err
	}
	describeInput[In](input.Properties)
	if forwardable {
		if input.Properties == nil {
			input.Properties = make(map[string]*jsonschema.Schema)
		}
		if _, exists := input.Properties["environmentId"]; !exists {
			input.Properties["environmentId"] = &jsonschema.Schema{
				Type:        "string",
				Description: "Optional linked peer environment ID to forward this tool call to. Omit or pass the local environment ID to run locally.",
			}
		}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return toolContract{}, err
	}
	doc, err := domain.DecodeJSONWithNumbers[map[string]any](raw)
	if err != nil {
		return toolContract{}, err
	}
	const resource = "urn:xocode:arguments"
	compiler := validator.NewCompiler()
	compiler.UseLoader(validator.SchemeURLLoader{})
	if err := compiler.AddResource(resource, doc); err != nil {
		return toolContract{}, err
	}
	check, err := compiler.Compile(resource)
	if err != nil {
		return toolContract{}, err
	}
	if reflect.TypeFor[Out]() == reflect.TypeFor[any]() {
		return toolContract{input: input, check: check}, nil
	}
	output, err := jsonschema.For[Out](nil)
	return toolContract{input: input, check: check, output: output}, err
}

func choices(field *jsonschema.Schema, values ...string) {
	field.Enum = make([]any, len(values))
	for i, v := range values {
		field.Enum[i] = v
	}
}

func describeInput[In any](p map[string]*jsonschema.Schema) {
	if field := p["limit"]; field != nil {
		field.Minimum = new(1.0)
		field.Maximum = new(100.0)
	}
	if field := p["cursor"]; field != nil {
		field.Minimum = new(0.0)
	}
	if field := p["timeoutMs"]; field != nil {
		field.Minimum = new(1.0)
		field.Maximum = new(45000.0)
	}
	if field := p["clientRequestId"]; field != nil {
		field.Description = "Reuse for retries of the same request only."
	}
	if field := p["threadId"]; field != nil {
		field.Description = "Target xocode thread ID."
	}
	if field := p["outputSchema"]; field != nil {
		field.Description = "JSON Schema for the result. Starts a separate turn. Read it with xo_thread_wait and untilOutput."
	}
	if field := p["attachmentIds"]; field != nil {
		field.Type = "array"
		field.Types = nil
		field.MinItems = new(1)
		field.MaxItems = new(domain.MaxAttachmentsPerMessage)
		field.UniqueItems = true
	}
	if field := p["attachments"]; field != nil {
		field.Types = nil
		field.Type = "array"
		field.MinItems = new(1)
		field.MaxItems = new(domain.MaxAttachmentsPerMessage)
		field.Items.Properties["id"].MinLength = new(1)
		describeUpload(field.Items.Properties)
	}
	if field := p["number"]; field != nil {
		field.Minimum = new(1.0)
	}
	if field := p["states"]; field != nil {
		choices(field.Items, "open", "closed", "merged")
	}
	if field := p["modelSelection"]; field != nil {
		field.Description = "Select a provider instance and model. For the current selection, options override inherited values and an empty options object clears them."
	}
	switch any(new(In)).(type) {
	case *prepareUploadInput:
		describeUpload(p["upload"].Properties)
	case *envPrefsUpdateInput:
		choices(p["followUpBehavior"], config.FollowUpBehaviorSteer, config.FollowUpBehaviorQueue)
	case *mcpServerUpdateInput:
		server := p["server"]
		value := &jsonschema.Schema{AnyOf: []*jsonschema.Schema{
			{Type: "string"},
			{Type: "object", Required: []string{"secretRef"}, AdditionalProperties: server.AdditionalProperties, Properties: map[string]*jsonschema.Schema{
				"secretRef": {Type: "string", MinLength: new(1)}, "prefix": {Type: "string"},
			}},
			{Type: "object", Required: []string{"stored"}, AdditionalProperties: server.AdditionalProperties, Properties: map[string]*jsonschema.Schema{
				"stored": {Enum: []any{true}},
			}},
		}}
		for _, key := range []string{"env", "headers"} {
			field := server.Properties[key]
			field.AdditionalProperties = value
			field.PropertyNames = &jsonschema.Schema{Type: "string", Pattern: `^[^=\s\x00]+$`}
		}
	case *delegateTaskInput:
		describeTarget(p)
		choices(p["role"], taskRoles...)
		choices(p["isolation"], "shared", "worktree")
		choices(p["mode"], "async", "wait")
		choices(p["completionWake"], "settled_only", "always")
	case *taskWakePolicyInput:
		choices(p["completionWake"], "settled_only", "always")
	case *createThreadsInput:
		p["threads"].Type = "array"
		p["threads"].Types = nil
		p["threads"].MinItems = new(1)
		p["threads"].MaxItems = new(maxBatchThreads)
		describeTarget(p["threads"].Items.Properties)
	case *threadLaunchInput:
		describeModes(p, false)
		choices(p["workspaceStrategy"].Properties["type"], "root", "existing_worktree", "worktree")
	case *worktreeListInput:
		choices(p["refKind"], "all", "local", "remote")
	case *threadReadInput:
		choices(p["view"], "messages", "activity")
		p["afterPosition"].Minimum = new(-1.0)
		p["beforePosition"].Minimum = new(0.0)
		p["textOffset"].Minimum = new(0.0)
		p["runLimit"].Minimum = new(1.0)
		p["runLimit"].Maximum = new(50.0)
		p["maxCharsPerItem"].Minimum = new(1.0)
		p["maxCharsPerItem"].Maximum = new(20000.0)
	case *threadListInput:
		choices(p["statuses"].Items, "idle", "preparing", "queued", "starting", "running", "waiting", "completed", "interrupted", "failed", "cancelled", "rolled_back")
		p["archived"].Description = "List only archived threads."
		p["clientRequestId"].Description = "The clientRequestId of your own xo_thread_launch. Lists only that thread."
	case *threadSearchInput:
		p["limit"].Maximum = new(float64(maxThreadSearchResults))
		p["limit"].Description = "1-50 results. Default 20."
	case *threadUpdateInput:
		choices(p["action"], "rename", "regenerate_title")
		p["tags"].Items.MinLength = new(1)
		p["tags"].UniqueItems = true
	case *threadSendInput:
		choices(p["mode"], "auto", "queue", "steer", "restart")
	case *threadTransferInput:
		choices(p["action"], "fork", "merge_back", "status")
		choices(p["sourcePoint"].Properties["type"], "latest_stable", "run", "checkpoint")
	case *threadOrganizeInput:
		choices(p["action"], "pin", "unpin", "snooze", "unsnooze", "settle", "unsettle", "archive", "unarchive", "mark_unread")
	case *queueInput:
		choices(p["action"], "list", "read", "edit", "cancel", "reorder", "promote_to_steer")
	case *sendToUserInput:
		p["message"].MaxLength = new(4000)
	case *pendingRequestInput:
		choices(p["action"], "list", "read", "respond")
		answer := &jsonschema.Schema{Type: "string", MinLength: new(1)}
		p["answers"].AdditionalProperties = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{answer, {Type: "array", MinItems: new(1), Items: answer, UniqueItems: true}}}
	case *requestSecretInput:
		choices(p["delivery"], "secretRef", "file")
		p["timeoutMs"].Maximum = new(3600000.0)
		p["clientRequestId"].Description = "Reuse within this provider session to retry the same prompt without asking again."
		p["fields"].Description = "Each field needs a unique name and a label. Returns a private file per field."
		p["fields"].MinItems = new(1)
		p["fields"].MaxItems = new(8)
	case *scheduleTaskInput:
		schedule := p["schedule"].Properties
		choices(schedule["type"], "interval", "fixed_time", "once", "webhook")
		schedule["everyMs"].Minimum = new(1000.0)
		schedule["weekdays"].Items.Minimum = new(0.0)
		schedule["weekdays"].Items.Maximum = new(6.0)
	case *workflowInput:
		choices(p["action"], "list", "read", "questions", "store", "hooks", "start", "signal", "resume", "cancel", "store_set", "store_delete")
		choices(p["status"], "pending", "running", "waiting", "paused", "completed", "failed", "stopped", "cancelled")
	case *writePRGuidesInput:
		p["pullRequests"].Type = "array"
		p["pullRequests"].Types = nil
		p["pullRequests"].MinItems = new(1)
		p["pullRequests"].MaxItems = new(20)
	case *watchPRInput:
		choices(p["until"], "checks", "merged")
	case *prListInput:
		choices(p["state"], "open", "closed", "merged", "all")
	case *prReadInput:
		p["diffOffset"].Minimum = new(0.0)
		p["include"].UniqueItems = true
		choices(p["include"].Items, "body", "checks", "threads", "comments", "diff")
	case *prMergeInput, *prMergeStackInput:
		choices(p["method"], "merge", "squash", "rebase")
	case *prUpdateInput:
		choices(p["state"], "open", "closed")
	case *prReviewInput:
		choices(p["verdict"], "approve", "request_changes", "comment")
		choices(p["comments"].Items.Properties["side"], "LEFT", "RIGHT", "left", "right")
	case *ciLogsInput:
		p["tailLines"].Minimum = new(1.0)
		p["tailLines"].Maximum = new(2000.0)
	case *listIssuesInput:
		choices(p["state"], "open", "closed", "all")
	case *commentIssueInput:
		choices(p["audience"], "internal", "public")
	}
}

func describeUpload(p map[string]*jsonschema.Schema) {
	choices(p["type"], string(domain.AttachmentKindImage), string(domain.AttachmentKindFile))
	p["name"].MinLength = new(1)
	p["name"].MaxLength = new(255)
	p["sizeBytes"].Minimum = new(1.0)
	p["sizeBytes"].Maximum = new(float64(domain.MaxFileAttachmentBytes))
}

func describeModes(fields map[string]*jsonschema.Schema, inherit bool) {
	runtime := []string{"approval-required", "auto-accept-edits", "auto", "full-access"}
	interaction := []string{"default", "plan"}
	if inherit {
		runtime = append(runtime, "inherit")
		interaction = append(interaction, "inherit")
	}
	choices(fields["runtimeMode"], runtime...)
	choices(fields["interactionMode"], interaction...)
}

func describeTarget(fields map[string]*jsonschema.Schema) {
	describeModes(fields, true)
	properties := fields["target"].Properties
	value := &jsonschema.Schema{Types: []string{"string", "boolean", "number"}}
	properties["options"] = &jsonschema.Schema{
		Description: "Provider option IDs and values from orchestrator_capabilities. Omit to inherit or pass an empty object to clear.",
		AnyOf: []*jsonschema.Schema{
			{Type: "object", AdditionalProperties: value},
			{Type: "array", Items: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{"id": {Type: "string", MinLength: new(1)}, "value": value}, Required: []string{"id", "value"}}},
		},
	}
}
