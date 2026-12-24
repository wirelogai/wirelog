package dashboard

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const validSyncDashboard = `version: 1
id: product-growth
title: Product Growth
sections:
  - title: Acquisition
    cards:
      - id: signups
        title: Signups
        kind: chart
        viz: line
        query: signup {{range.stage}} | count by day
`

func TestLoadRejectsUnknownFieldsAndMultipleDocuments(t *testing.T) {
	_, _, err := Load(strings.NewReader(strings.Replace(validSyncDashboard, "title: Product Growth", "project_id: forbidden\ntitle: Product Growth", 1)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "field project_id not found")

	_, _, err = Load(strings.NewReader(validSyncDashboard + "\n---\n" + validSyncDashboard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exactly one document")
}

func TestLoadRejectsAnchors(t *testing.T) {
	for _, source := range []string{
		strings.Replace(validSyncDashboard, "title: Signups", "title: &name Signups", 1),
		strings.Replace(validSyncDashboard, "title: Acquisition", "title: &name Acquisition\n    title: *name", 1),
	} {
		_, _, err := Load(strings.NewReader(source))
		require.ErrorIs(t, err, errAnchors)
	}
}

func TestValidateSync(t *testing.T) {
	validate := func(change func(d *Dashboard)) error {
		d, source, err := Load(strings.NewReader(validSyncDashboard))
		require.NoError(t, err)
		d.Variables = map[string]Variable{"plan": {Type: VariableSelect, Default: "pro", Options: []VariableOption{{Label: "Pro", Value: "pro"}}}}
		change(d)
		require.NoError(t, Validate(d))
		config, err := json.Marshal(d)
		require.NoError(t, err)
		return ValidateSync(d, string(source), config)
	}
	card := func(d *Dashboard) *Card { return &d.Sections[0].Cards[0] }
	long := strings.Repeat("x", 2000)

	for name, change := range map[string]func(d *Dashboard){
		"plain":                    func(*Dashboard) {},
		"event named like a key":   func(d *Dashboard) { card(d).Query = "task_completed | count" },
		"property named like keys": func(d *Dashboard) { card(d).Query = "signup | count by event_properties.risk_assessment" },
	} {
		require.NoError(t, validate(change), name)
	}
	for name, change := range map[string]func(d *Dashboard){
		"secret key":     func(d *Dashboard) { d.Title = "sk_" + strings.Repeat("0a", 16) },
		"access token":   func(d *Dashboard) { card(d).Markdown = "use aat_" + strings.Repeat("0a", 20) },
		"unknown stage":  func(d *Dashboard) { card(d).Query = "signup | not_a_stage" },
		"nested option":  func(d *Dashboard) { card(d).Options = map[string]any{"x": map[string]any{"admin": true}} },
		"unknown option": func(d *Dashboard) { card(d).Options = map[string]any{"__proto__": "x"} },
		"long option":    func(d *Dashboard) { card(d).Options = map[string]any{"x": long} },
		"long card id":   func(d *Dashboard) { card(d).ID = long },
		"long kind":      func(d *Dashboard) { card(d).Kind = CardKind(long) },
		"long timezone":  func(d *Dashboard) { d.Timezone = long },
		"long label":     func(d *Dashboard) { d.Variables["plan"].Options[0].Label = long },
		"long fragment":  func(d *Dashboard) { d.Variables["plan"].Options[0].Fragment = long },
		"long name":      func(d *Dashboard) { d.Variables[long] = d.Variables["plan"] },
		"large as a whole": func(d *Dashboard) {
			for i := range 20 {
				d.Sections[0].Cards = append(d.Sections[0].Cards, Card{
					ID: fmt.Sprint("note", i), Title: "Note", Kind: CardMarkdown, Viz: VizMarkdown, Markdown: strings.Repeat("x", maxSyncMarkdownBytes),
				})
			}
		},
	} {
		require.Error(t, validate(change), name)
	}
}

// A viewer can choose any option, so a broken one must not wait for them.
func TestValidateSyncCompilesEveryOption(t *testing.T) {
	const source = `version: 1
title: Options
variables:
  browser:
    type: select
    default: all
    options:
      - {label: All, value: all, fragment: ""}
      - {label: Chrome, value: chrome, fragment: "%s"}
sections:
  - title: Main
    cards:
      - {id: total, title: Total, kind: table, viz: table, query: "page_view {{browser.fragment}} | last 7d | count"}
`
	for fragment, want := range map[string]string{
		`| where _browser = 'Chrome'`: "",
		`| no_such_stage x`:           `card total with browser = "chrome" parse`,
		`| depth 5`:                   `card total with browser = "chrome" parse`,
	} {
		text := fmt.Sprintf(source, strings.ReplaceAll(fragment, "'", `\"`))
		d, _, err := Load(strings.NewReader(text))
		require.NoError(t, err)
		config, err := json.Marshal(d)
		require.NoError(t, err)
		err = ValidateSync(d, text, config)
		if want == "" {
			assert.NoError(t, err)
		} else {
			assert.ErrorContains(t, err, want)
		}
	}
}
