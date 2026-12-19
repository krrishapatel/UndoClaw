package main

import (
	"github.com/krrishapatel/UndoClaw/internal/agent"
	"github.com/krrishapatel/UndoClaw/internal/claude"
	"github.com/krrishapatel/UndoClaw/internal/workspace"
)

// newModel builds the model backend named in config.json.
func newModel(cfg workspace.Config) (agent.Model, error) {
	name := cfg.Model
	if name == "" {
		name = "claude-opus-5-5"
	}
	return claude.New(name), nil
}
