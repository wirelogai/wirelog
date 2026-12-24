//nolint:err113,gochecknoglobals,gocritic,noinlineerr,perfsprint // Validation returns detailed user-facing location errors and walks mirrored value structs.
package dashboard

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"wirelog/internal/query"
)

const (
	maxSyncSections        = 24
	maxSyncCards           = 120
	maxSyncVariables       = 24
	maxSyncVariableOptions = 200
	maxSyncQueriesPerCard  = 8
	maxSyncTitleBytes      = 256
	maxSyncQueryBytes      = 16 << 10
	maxSyncMarkdownBytes   = 64 << 10
	maxSyncFragmentBytes   = 1 << 10
	maxSyncFragments       = 24
	maxSyncConfigBytes     = 1 << 20
)

// secretPatternRE matches the keys that WireLog creates, and no event name, such
// as task_completed.
var secretPatternRE = regexp.MustCompile(`\b(?:sk_[0-9a-z]{32}|ak_[0-9a-z]{32}|aat_[0-9a-z]{40})\b`)

var allowedCardOptions = map[string]struct{}{
	"calculate":     {},
	"denominator_y": {},
	"numerator_y":   {},
	"series":        {},
	"x":             {},
	"y":             {},
}

// ValidateSync applies server-side resource and query limits before a dashboard is
// persisted. The credential check reads both what was written and config, its
// JSON, because YAML can spell a key with escapes.
func ValidateSync(d *Dashboard, source string, config []byte) error {
	if len(config) > maxSyncConfigBytes {
		return fmt.Errorf("dashboard is larger than 1 MB")
	}
	if secretPatternRE.MatchString(source) || secretPatternRE.Match(config) {
		return fmt.Errorf("dashboard contains a WireLog API key; remove it and rotate the key")
	}
	if tooLong(maxSyncTitleBytes, d.Title, d.Refresh, d.Timezone) {
		return fmt.Errorf("dashboard title, refresh, or timezone is too long")
	}
	if len(d.Sections) > maxSyncSections {
		return fmt.Errorf("dashboard has more than %d sections", maxSyncSections)
	}
	if len(d.Variables) > maxSyncVariables {
		return fmt.Errorf("dashboard has more than %d variables", maxSyncVariables)
	}
	selected := make(map[string]string, len(d.Variables))
	for name, variable := range d.Variables {
		if variable.Type == VariableInput && variable.Required && variable.Default == "" {
			selected[name] = "viewer@example.com"
		}
	}
	check := &syncCheck{dashboard: d, selected: selected, tried: map[string]bool{}}
	for name, variable := range d.Variables {
		if len(variable.Options) > maxSyncVariableOptions {
			return fmt.Errorf("variable %q has more than %d options", name, maxSyncVariableOptions)
		}
		if err := validateSyncVariable(name, variable); err != nil {
			return err
		}
		if strings.TrimSpace(variable.Query) != "" {
			if err := check.query("variable "+name, variable.Query); err != nil {
				return err
			}
		}
	}

	cardCount := 0
	for _, section := range d.Sections {
		if len(section.Title) > maxSyncTitleBytes {
			return fmt.Errorf("section title is too long")
		}
		cardCount += len(section.Cards)
		if cardCount > maxSyncCards {
			return fmt.Errorf("dashboard has more than %d cards", maxSyncCards)
		}
		for _, card := range section.Cards {
			if err := check.card(card); err != nil {
				return err
			}
		}
	}
	return nil
}

// tooLong reports whether any of the texts is longer than limit bytes.
func tooLong(limit int, texts ...string) bool {
	return slices.ContainsFunc(texts, func(text string) bool { return len(text) > limit })
}

func validateSyncVariable(name string, variable Variable) error {
	if tooLong(maxSyncTitleBytes, name) {
		return fmt.Errorf("a variable name is too long")
	}
	if tooLong(maxSyncTitleBytes, variable.Label, variable.Default, variable.ValueColumn, variable.LabelColumn, variable.Placeholder) ||
		tooLong(maxSyncFragmentBytes, variable.FragmentTemplate) {
		return fmt.Errorf("variable %q has a text that is too long", name)
	}
	for _, option := range variable.Options {
		if tooLong(maxSyncTitleBytes, option.Label, option.Value) || tooLong(maxSyncFragmentBytes, option.Fragment) {
			return fmt.Errorf("variable %q has an option that is too long", name)
		}
	}
	if len(variable.Fragments) > maxSyncFragments {
		return fmt.Errorf("variable %q has more than %d fragments", name, maxSyncFragments)
	}
	for key, fragment := range variable.Fragments {
		if tooLong(maxSyncTitleBytes, key, fragment.ExactField, fragment.DomainField) {
			return fmt.Errorf("variable %q has a fragment that is too long", name)
		}
	}
	return nil
}

// syncCheck compiles a dashboard's queries as a viewer first sees them, and each
// option of a variable in the first query that uses it.
type syncCheck struct {
	dashboard *Dashboard
	selected  map[string]string
	tried     map[string]bool
}

func (c *syncCheck) card(card Card) error {
	if tooLong(maxSyncTitleBytes, card.ID) {
		return fmt.Errorf("a card id is too long")
	}
	if tooLong(maxSyncTitleBytes, card.Title, string(card.Kind), string(card.Viz)) {
		return fmt.Errorf("card %q title, kind, or viz is too long", card.ID)
	}
	if len(card.Markdown) > maxSyncMarkdownBytes {
		return fmt.Errorf("card %q markdown is too long", card.ID)
	}
	if len(card.Queries) > maxSyncQueriesPerCard {
		return fmt.Errorf("card %q has more than %d queries", card.ID, maxSyncQueriesPerCard)
	}
	for key, value := range card.Options {
		if _, ok := allowedCardOptions[key]; !ok {
			return fmt.Errorf("card %q uses unsupported option %q", card.ID, key)
		}
		text, ok := value.(string)
		if !ok {
			return fmt.Errorf("card %q option %q must be a string", card.ID, key)
		}
		if tooLong(maxSyncTitleBytes, text) {
			return fmt.Errorf("card %q option %q is too long", card.ID, key)
		}
	}
	if strings.TrimSpace(card.Query) != "" {
		return c.query("card "+card.ID, card.Query)
	}
	for _, named := range card.Queries {
		if tooLong(maxSyncTitleBytes, named.Name) {
			return fmt.Errorf("card %q has a query name that is too long", card.ID)
		}
		if err := c.query("card "+card.ID+" query "+named.Name, named.Query); err != nil {
			return err
		}
	}
	return nil
}

func (c *syncCheck) query(location, queryText string) error {
	if len(queryText) > maxSyncQueryBytes {
		return fmt.Errorf("%s query is too long", location)
	}
	if err := c.compile(location, queryText, c.selected); err != nil {
		return err
	}
	for _, reference := range templateRefRE.FindAllStringSubmatch(queryText, -1) {
		name := reference[1]
		if c.tried[name] {
			continue
		}
		c.tried[name] = true
		variable := c.dashboard.Variables[name]
		if variable.Type != VariableSelect {
			continue
		}
		for _, option := range variable.Options {
			selected := maps.Clone(c.selected)
			selected[name] = option.Value
			if err := c.compile(fmt.Sprintf("%s with %s = %q", location, name, option.Value), queryText, selected); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *syncCheck) compile(location, queryText string, selected map[string]string) error {
	rendered, err := RenderQueryTemplate(queryText, c.dashboard, selected)
	if err != nil {
		return fmt.Errorf("%s template: %w", location, err)
	}
	parsed, err := query.Parse(rendered)
	if err != nil {
		return fmt.Errorf("%s parse: %w", location, err)
	}
	_, err = query.Compile(parsed, "00000000-0000-0000-0000-000000000000", 1000, 0)
	if err != nil {
		return fmt.Errorf("%s compile: %w", location, err)
	}
	return nil
}
