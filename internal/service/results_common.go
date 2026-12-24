package service

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
)

const (
	defaultResultsEnvironment = "production"
	diagnosticPass            = "pass"
	diagnosticWarn            = "warn"
	choiceResultAlpha         = 0.05
)

// ErrInvalidChoiceResultRequest is returned for unsupported choice result modifiers.
var ErrInvalidChoiceResultRequest = errors.New("invalid choice result request")

// VariantResult is one variant's unit-level aggregate.
type VariantResult struct {
	VariantKey     string  `json:"variant_key"`
	Exposures      int64   `json:"exposures"`
	Conversions    int64   `json:"conversions"`
	ConversionRate float64 `json:"conversion_rate"`
}

// VariantComparison compares a treatment variant to the control.
type VariantComparison struct { //nolint:govet // field order follows the public result packet shape.
	VariantKey     string    `json:"variant_key"`
	ControlKey     string    `json:"control_key"`
	LiftAbsolute   float64   `json:"lift_absolute"`
	LiftRelative   float64   `json:"lift_relative"`
	CI95           []float64 `json:"ci95"`
	PValue         float64   `json:"p_value"`
	PValueAdjusted float64   `json:"p_value_adjusted"`
	Alpha          float64   `json:"alpha"`
	Significant    bool      `json:"significant"`
}

// ResultDiagnostics summarizes trust checks that must precede winner language.
type ResultDiagnostics struct {
	SRM             string `json:"srm"`
	VariantJumping  string `json:"variant_jumping"`
	Guardrails      string `json:"guardrails"`
	SampleSize      string `json:"sample_size"`
	Runtime         string `json:"runtime"`
	MissingOutcomes string `json:"missing_outcomes"`
}

func compareVariants(variants []VariantResult) []VariantComparison {
	if len(variants) < 2 {
		return nil
	}
	control := variants[0]
	comparisons := make([]VariantComparison, 0, len(variants)-1)
	for _, variant := range variants[1:] {
		diff := variant.ConversionRate - control.ConversionRate
		relative := 0.0
		if control.ConversionRate != 0 {
			relative = diff / control.ConversionRate
		}
		se := pooledStdErr(control, variant)
		low := diff
		high := diff
		pValue := 1.0
		if se > 0 {
			z := diff / se
			low = diff - 1.96*se
			high = diff + 1.96*se
			pValue = math.Erfc(math.Abs(z) / math.Sqrt2)
		}
		comparisons = append(comparisons, VariantComparison{
			VariantKey:     variant.VariantKey,
			ControlKey:     control.VariantKey,
			LiftAbsolute:   diff,
			LiftRelative:   relative,
			CI95:           []float64{low, high},
			PValue:         pValue,
			PValueAdjusted: pValue,
			Alpha:          choiceResultAlpha,
			Significant:    pValue < choiceResultAlpha,
		})
	}
	return comparisons
}

func pooledStdErr(control, treatment VariantResult) float64 {
	if control.Exposures == 0 || treatment.Exposures == 0 {
		return 0
	}
	p1 := control.ConversionRate
	p2 := treatment.ConversionRate
	return math.Sqrt((p1*(1-p1))/float64(control.Exposures) + (p2*(1-p2))/float64(treatment.Exposures))
}

func resultWarnings(diag *ResultDiagnostics) []string {
	out := []string{"sample_ratio_mismatch"} // choice() declares no expected split to check against
	if diag.VariantJumping != diagnosticPass {
		out = append(out, "variant_jumping")
	}
	if diag.SampleSize != diagnosticPass {
		out = append(out, "minimum_sample_not_met")
	}
	if diag.MissingOutcomes != diagnosticPass {
		out = append(out, "missing_outcomes")
	}
	return out
}

func passFail(ok bool) string {
	if ok {
		return diagnosticPass
	}
	return diagnosticWarn
}

func durationSeconds(raw string) (uint32, error) {
	unit := raw[len(raw)-1:]
	valueText := raw[:len(raw)-1]
	var multiplier time.Duration
	switch unit {
	case "m":
		multiplier = time.Minute
	case "h":
		multiplier = time.Hour
	case "d":
		multiplier = 24 * time.Hour
	case "w":
		multiplier = 7 * 24 * time.Hour
	default:
		return 0, fmt.Errorf("%w: invalid duration", ErrInvalidChoiceResultRequest)
	}
	value, err := strconv.ParseUint(valueText, 10, 32)
	if err != nil || value == 0 {
		return 0, fmt.Errorf("%w: invalid duration", ErrInvalidChoiceResultRequest)
	}
	seconds := value * uint64(multiplier/time.Second)
	if seconds > uint64(^uint32(0)) {
		return 0, fmt.Errorf("%w: duration too large", ErrInvalidChoiceResultRequest)
	}
	return uint32(seconds), nil
}
