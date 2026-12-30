package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"wirelog/internal/db"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

const (
	defaultChoiceResultWindow = "7d"
	// Visitors report which variant they saw, so any name can appear.
	maxChoiceVariants = 100
)

// ChoiceResultsService computes result packets for client-side choice() calls.
type ChoiceResultsService struct {
	CH driver.Conn
}

// ChoiceResultPacket is the machine-readable result packet for one choice key.
type ChoiceResultPacket struct { //nolint:govet // JSON layout mirrors API response contract.
	GeneratedAt     time.Time           `json:"generated_at"`
	Variants        []VariantResult     `json:"variants"`
	Comparisons     []VariantComparison `json:"comparisons"`
	Diagnostics     ResultDiagnostics   `json:"diagnostics"`
	Warnings        []string            `json:"warnings"`
	ChoiceKey       string              `json:"choice_key"`
	EnvironmentKey  string              `json:"environment_key"`
	ConversionEvent string              `json:"conversion_event"`
	Unit            string              `json:"unit,omitempty"`
	Window          string              `json:"window"`
	Method          string              `json:"method"`
	DecisionStatus  string              `json:"decision_status"`
}

// Results computes conversion results for exposures emitted by choice().
func (s *ChoiceResultsService) Results(
	ctx context.Context,
	projectID string,
	environmentKey string,
	choiceKey string,
	conversionEvent string,
	unit string,
	window string,
) (*ChoiceResultPacket, error) {
	if environmentKey == "" {
		environmentKey = defaultResultsEnvironment
	}
	if conversionEvent == "" || conversionEvent == "primary" {
		return nil, fmt.Errorf("%w: choice results require a conversion event", ErrInvalidChoiceResultRequest)
	}
	if unit != "" && !slices.Contains([]string{"user_id", "device_id", "session_id"}, unit) {
		return nil, fmt.Errorf("%w: unsupported choice unit %q", ErrInvalidChoiceResultRequest, unit)
	}
	if window == "" {
		window = defaultChoiceResultWindow
	}
	windowSeconds, err := durationSeconds(window)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid choice result window %q", ErrInvalidChoiceResultRequest, window)
	}
	variants, err := s.queryChoiceConversionRows(ctx, projectID, environmentKey, choiceKey, conversionEvent, unit, windowSeconds)
	if err != nil {
		return nil, err
	}
	truncated := len(variants) > maxChoiceVariants
	variants = variants[:min(len(variants), maxChoiceVariants)]
	slices.SortFunc(variants, func(a, b VariantResult) int { return strings.Compare(a.VariantKey, b.VariantKey) })
	jumpers, err := s.choiceVariantJumpers(ctx, projectID, environmentKey, choiceKey, unit)
	if err != nil {
		return nil, err
	}
	packet := &ChoiceResultPacket{
		GeneratedAt:     time.Now().UTC(),
		ChoiceKey:       choiceKey,
		EnvironmentKey:  environmentKey,
		ConversionEvent: conversionEvent,
		Unit:            unit,
		Window:          window,
		Method:          "fixed_horizon",
		Variants:        variants,
		Comparisons:     compareVariants(variants),
		Diagnostics:     choiceDiagnostics(variants, jumpers),
		DecisionStatus:  "do_not_ship", // the sample ratio is never confirmed
	}
	packet.Warnings = resultWarnings(&packet.Diagnostics)
	if truncated {
		packet.Warnings = append(packet.Warnings, "only_the_100_most_seen_variants")
	}
	return packet, nil
}

func (s *ChoiceResultsService) queryChoiceConversionRows(
	ctx context.Context,
	projectID string,
	environmentKey string,
	choiceKey string,
	conversionEvent string,
	unit string,
	windowSeconds uint32,
) ([]VariantResult, error) {
	rows, err := s.CH.Query(ctx, choiceConversionResultsSQL(),
		db.Param("projectID", projectID),
		db.Param("environmentKey", environmentKey),
		db.Param("choiceKey", choiceKey),
		db.Param("conversionEvent", conversionEvent),
		db.Param("unit", unit),
		db.Param("windowSeconds", windowSeconds),
		db.Param("maxVariants", uint32(maxChoiceVariants+1)),
	)
	if err != nil {
		return nil, fmt.Errorf("query choice results: %w", err)
	}
	defer rows.Close()
	var variants []VariantResult
	for rows.Next() {
		var row VariantResult
		scanErr := rows.Scan(&row.VariantKey, &row.Exposures, &row.Conversions)
		if scanErr != nil {
			return nil, fmt.Errorf("scan choice result row: %w", scanErr)
		}
		if row.Exposures > 0 {
			row.ConversionRate = float64(row.Conversions) / float64(row.Exposures)
		}
		variants = append(variants, row)
	}
	rowsErr := rows.Err()
	if rowsErr != nil {
		return nil, fmt.Errorf("iterate choice result rows: %w", rowsErr)
	}
	return variants, nil
}

func (s *ChoiceResultsService) choiceVariantJumpers(
	ctx context.Context,
	projectID string,
	environmentKey string,
	choiceKey string,
	unit string,
) (int64, error) {
	var jumpers int64
	err := s.CH.QueryRow(ctx, choiceVariantJumpersSQL(),
		db.Param("projectID", projectID),
		db.Param("environmentKey", environmentKey),
		db.Param("choiceKey", choiceKey),
		db.Param("unit", unit),
	).Scan(&jumpers)
	if err != nil {
		return 0, fmt.Errorf("query choice variant jumping: %w", err)
	}
	return jumpers, nil
}

func choiceDiagnostics(variants []VariantResult, jumpers int64) ResultDiagnostics {
	totalConversions := int64(0)
	smallSample := len(variants) == 0
	for i := range variants {
		totalConversions += variants[i].Conversions
		if variants[i].Exposures < 30 {
			smallSample = true
		}
	}
	return ResultDiagnostics{
		SRM:             diagnosticWarn,
		VariantJumping:  passFail(jumpers == 0),
		Guardrails:      diagnosticPass,
		SampleSize:      passFail(!smallSample),
		Runtime:         diagnosticPass,
		MissingOutcomes: passFail(totalConversions > 0),
	}
}

func choiceConversionResultsSQL() string {
	return `
		WITH exposures AS (
			SELECT
				variant_key,
				unit,
				subject_key,
				min(exposed_at) AS exposed_at
			FROM (
				SELECT
					variant_key,
					randomization_unit AS unit,
					exposed_at,
					multiIf(
						randomization_unit = 'user_id', user_id,
						randomization_unit = 'device_id', device_id,
						randomization_unit = 'session_id', session_id,
						subject_key_hash
					) AS subject_key
				FROM choice_exposures FINAL
				WHERE project_id = {projectID:UUID}
				  AND environment_key = {environmentKey:String}
				  AND choice_key = {choiceKey:String}
				  AND reason = 'client_choice'
				  AND ({unit:String} = '' OR randomization_unit = {unit:String})
			)
			WHERE subject_key != ''
			GROUP BY variant_key, unit, subject_key
		),
		outcomes AS (
			SELECT 'user_id' AS unit, user_id AS subject_key, min(time) AS converted_at
			FROM events FINAL
			WHERE project_id = {projectID:UUID}
			  AND event_type = {conversionEvent:String}
			  AND ({unit:String} = '' OR {unit:String} = 'user_id')
			  AND user_id != ''
			GROUP BY subject_key
			UNION ALL
			SELECT 'device_id' AS unit, device_id AS subject_key, min(time) AS converted_at
			FROM events FINAL
			WHERE project_id = {projectID:UUID}
			  AND event_type = {conversionEvent:String}
			  AND ({unit:String} = '' OR {unit:String} = 'device_id')
			  AND device_id != ''
			GROUP BY subject_key
			UNION ALL
			SELECT 'session_id' AS unit, session_id AS subject_key, min(time) AS converted_at
			FROM events FINAL
			WHERE project_id = {projectID:UUID}
			  AND event_type = {conversionEvent:String}
			  AND ({unit:String} = '' OR {unit:String} = 'session_id')
			  AND session_id != ''
			GROUP BY subject_key
		)
		SELECT
			e.variant_key,
			toInt64(count()) AS exposures,
			toInt64(countIf(o.converted_at >= e.exposed_at AND o.converted_at < e.exposed_at + toIntervalSecond({windowSeconds:UInt32}))) AS conversions
		FROM exposures e
		LEFT JOIN outcomes o ON e.unit = o.unit AND e.subject_key = o.subject_key
		GROUP BY e.variant_key
		ORDER BY exposures DESC, e.variant_key
		LIMIT {maxVariants:UInt32}
	`
}

func choiceVariantJumpersSQL() string {
	return `
		SELECT toInt64(count())
		FROM (
			SELECT unit, subject_key
			FROM (
				SELECT
					variant_key,
					randomization_unit AS unit,
					multiIf(
						randomization_unit = 'user_id', user_id,
						randomization_unit = 'device_id', device_id,
						randomization_unit = 'session_id', session_id,
						subject_key_hash
					) AS subject_key
				FROM choice_exposures FINAL
				WHERE project_id = {projectID:UUID}
				  AND environment_key = {environmentKey:String}
				  AND choice_key = {choiceKey:String}
				  AND reason = 'client_choice'
				  AND ({unit:String} = '' OR randomization_unit = {unit:String})
			)
			WHERE subject_key != ''
			GROUP BY unit, subject_key
			HAVING uniqExact(variant_key) > 1
		)
	`
}
