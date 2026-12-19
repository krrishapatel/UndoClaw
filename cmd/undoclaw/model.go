package main

import (
	"errors"

	"github.com/krrishapatel/UndoClaw/internal/agent"
	"github.com/krrishapatel/UndoClaw/internal/workspace"
)

// newModel builds the model backend. The Claude backend needs the Anthropic
// Go SDK, which is added in the next step.
func newModel(cfg workspace.Config) (agent.Model, error) {
	return nil, errors.New("no model backend yet: the Claude backend needs the Anthropic Go SDK (go get github.com/anthropics/anthropic-sdk-go/v2)")
}
