package config

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// RequestLimit counts simultaneous executions. Zero explicitly opts out of a default.
type RequestLimit int

func (r *RequestLimit) UnmarshalYAML(node *yaml.Node) error {
	var limit int
	if node.Tag != "!!int" || node.Decode(&limit) != nil || limit < 0 || limit > 1_000_000 {
		return fmt.Errorf("request concurrency must be an integer between 0 and 1000000")
	}
	*r = RequestLimit(limit)
	return nil
}

type RequestConcurrencyConfig struct {
	Global      RequestLimit            `yaml:"global,omitempty" json:"global,omitempty"`
	PerFile     RequestLimit            `yaml:"per-file,omitempty" json:"per-file,omitempty"`
	PerProvider RequestLimit            `yaml:"per-provider,omitempty" json:"per-provider,omitempty"`
	Files       map[string]RequestLimit `yaml:"files,omitempty" json:"files,omitempty"`
	// Providers is derived from api-keys.<family>[].concurrency, never from key material.
	Providers map[string]RequestLimit `yaml:"-" json:"-"`
}

// Decode the original groups before normalization can filter or reorder individual
// keys. Group names need not be unique. Only same-name siblings need an ordinal.
func (cfg *Config) bindRequestConcurrency(source *yaml.Node) error {
	c := &cfg.RequestConcurrency
	for name := range c.Files {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name {
			return fmt.Errorf("requests.concurrency.files requires a non-empty filename without surrounding spaces")
		}
	}
	c.Providers = nil
	for _, family := range v8KeyFamilies {
		groups := yamlPath(source, "api-keys."+family.current)
		if groups == nil {
			// Use the same names and boundaries before and after v8 migration.
			legacy := yamlPath(source, family.old)
			if legacy == nil || legacy.Kind != yaml.SequenceNode {
				continue
			}
			groups = GroupLegacyKeys(legacy, family.current)
		}
		seen := make(map[string]int)
		offset := 0
		for i, group := range groups.Content {
			name := ""
			if n := yamlPath(group, "name"); n != nil {
				name = strings.TrimSpace(n.Value)
			}
			id := fmt.Sprintf("%s:%d:%s", family.current, seen[name], name)
			seen[name]++
			if n := yamlPath(group, "concurrency"); n != nil {
				path := fmt.Sprintf("api-keys.%s[%d].concurrency", family.current, i)
				var rule RequestLimit
				if err := rule.UnmarshalYAML(n); err != nil {
					return fmt.Errorf("%s: %w", path, err)
				}
				if c.Providers == nil {
					c.Providers = make(map[string]RequestLimit)
				}
				c.Providers[id] = rule
			}
			if family.current == "openai-compatibility" {
				cfg.OpenAICompatibility[i].ConcurrencyGroup = id
				continue
			}
			keys := yamlPath(group, "keys")
			for range keys.Content {
				switch family.current {
				case "gemini":
					cfg.GeminiKey[offset].ConcurrencyGroup = id
				case "interactions":
					cfg.InteractionsKey[offset].ConcurrencyGroup = id
				case "vertex":
					cfg.VertexCompatAPIKey[offset].ConcurrencyGroup = id
				case "claude":
					cfg.ClaudeKey[offset].ConcurrencyGroup = id
				case "codex":
					cfg.CodexKey[offset].ConcurrencyGroup = id
				case "xai":
					cfg.XAIKey[offset].ConcurrencyGroup = id
				case "meta":
					cfg.MetaKey[offset].ConcurrencyGroup = id
				}
				offset++
			}
		}
	}
	return nil
}
