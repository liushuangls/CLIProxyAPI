package synthesizer

import (
	"fmt"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestRequestConcurrencyGroupIdentity(t *testing.T) {
	for _, family := range config.CredentialKeyFamilies() {
		t.Run(family.Name, func(t *testing.T) {
			raw := fmt.Sprintf(`requests:
  concurrency:
    global: 4
    per-file: 2
    files: {a.json: 0}
    per-provider: 1
api-keys:
  %s:
    - name: same
      base-url: https://example.invalid
      concurrency: 3
      keys: [{api-key: key1}, {api-key: key2}]
    - name: same
      base-url: https://example.invalid
      keys: [{api-key: key3}]
`, family.Name)
			cfg, err := config.ParseConfigBytes([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			cfg = cfg.CloneForRuntime()
			c := cfg.RequestConcurrency
			if c.Global != 4 || c.PerFile != 2 || c.PerProvider != 1 || len(c.Files) != 1 {
				t.Fatalf("limits: %+v", c)
			}
			rows, err := NewConfigSynthesizer().Synthesize(&SynthesisContext{Config: cfg})
			if err != nil || len(rows) != 3 {
				t.Fatalf("got %d entries, err=%v", len(rows), err)
			}
			key := rows[0].Attributes["concurrency_group"]
			other := rows[2].Attributes["concurrency_group"]
			if key == "" || key != rows[1].Attributes["concurrency_group"] || other == key || other == "" || c.Providers[key] != 3 || len(c.Providers) != 1 {
				t.Fatalf("group limits %v first=%q other=%q", c.Providers, key, other)
			}
		})
	}
}

func TestRequestConcurrencyValidation(t *testing.T) {
	for _, raw := range []string{
		"requests: {concurrency: {global: -1}}",
		"requests: {concurrency: {global: 1.5}}",
		"requests: {concurrency: {per-provider: 1000001}}",
		"requests: {concurrency: {per-file: {mode: typo}}}",
		"requests: {concurrency: {files: {a.json: -2}}}",
		"api-keys: {claude: [{name: c, keys: [], concurrency: {limit: 1, mode: other}}]}",
		"api-keys: {openai-compatibility: [{name: o, keys: [{api-key: x, concurrency: 1}]}]}",
	} {
		if _, err := config.ParseConfigBytes([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}
