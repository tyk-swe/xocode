package provider

import "context"

type TextRequest struct {
	Prompt string
	Model  string
}

type TextGenerator interface {
	GenerateText(ctx context.Context, req TextRequest) (string, error)
}
