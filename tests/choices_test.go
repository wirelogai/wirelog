package tests

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChoiceResults_EndToEnd(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")

	for i := range 60 {
		userID := fmt.Sprintf("choice_user_%03d", i)
		variant := "welcome"
		if i >= 30 {
			variant = "best"
		}
		logChoiceExposure(t, deps, project.PublicKey, userID, "landing_h1", variant)
		if variant == "best" && i%2 == 0 {
			trackChoiceOutcome(t, deps, project.PublicKey, userID, "signup")
		}
	}
	require.NoError(t, deps.Buffer.Flush(t.Context()))

	body := queryChoiceJSON(t, deps, project.SecretKey, `choice landing_h1 | results signup | window 7d | unit user_id`)
	delete(body, "generated_at")
	comparisons, ok := body["comparisons"].([]any)
	require.True(t, ok)
	require.Len(t, comparisons, 1)
	comparison, ok := comparisons[0].(map[string]any)
	require.True(t, ok)
	assert.InDeltaSlice(t, []float64{-0.67892, -0.32108}, comparison["ci95"], 1e-5)
	assert.InDelta(t, 4.32046e-08, comparison["p_value"], 1e-12)
	assert.InDelta(t, 4.32046e-08, comparison["p_value_adjusted"], 1e-12)
	delete(comparison, "ci95")
	delete(comparison, "p_value")
	delete(comparison, "p_value_adjusted")
	assert.JSONEq(t, `{
		"choice_key": "landing_h1", "environment_key": "production", "conversion_event": "signup",
		"unit": "user_id", "window": "7d", "method": "fixed_horizon", "decision_status": "do_not_ship",
		"variants": [
			{"variant_key": "best", "exposures": 30, "conversions": 15, "conversion_rate": 0.5},
			{"variant_key": "welcome", "exposures": 30, "conversions": 0, "conversion_rate": 0}
		],
		"comparisons": [{
			"variant_key": "welcome", "control_key": "best", "lift_absolute": -0.5, "lift_relative": -1,
			"alpha": 0.05, "significant": true
		}],
		"diagnostics": {
			"srm": "warn", "variant_jumping": "pass", "guardrails": "pass",
			"sample_size": "pass", "runtime": "pass", "missing_outcomes": "pass"
		},
		"warnings": ["sample_ratio_mismatch"]
	}`, string(mustJSON(t, body)))
}

func TestChoiceRecords_WhereOrCannotReadAnotherProject(t *testing.T) {
	deps := setupDeps(t)
	projectA, projectB := createTestProject(t, deps, "A"), createTestProject(t, deps, "B")

	insertTestChoiceExposure(t, deps, projectA.ID, "choice-scope-a", "project-a-user", time.Now())
	insertTestChoiceExposure(t, deps, projectB.ID, "choice-scope-b", "", time.Now())
	requireStored(t, deps, projectA.ID, 1, "choice_exposures")
	requireStored(t, deps, projectB.ID, 1, "choice_exposures")

	body := queryChoiceJSON(t, deps, projectA.SecretKey,
		"choice test_choice | where user_id exists or user_id not exists | list")
	rows, ok := body["rows"].([]any)
	require.True(t, ok)
	require.Len(t, rows, 1)
	row, ok := rows[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "project-a-user", row["user_id"])
}

func logChoiceExposure(t *testing.T, router http.Handler, publicKey, userID, choiceKey, variantKey string) {
	t.Helper()
	body := map[string]any{
		"event_type": "wirelog.exposure",
		"user_id":    userID,
		"event_properties": map[string]any{
			"environment_key":    "production",
			"choice_key":         choiceKey,
			"choice_kind":        "choice",
			"choice_version":     "test",
			"variant_key":        variantKey,
			"variant_weight":     "1",
			"randomization_unit": "user_id",
			"assignment_id":      "chas_" + userID,
			"allocation_key":     choiceKey,
			"reason":             "client_choice",
		},
	}
	requireStatus(t, track(t, router, publicKey, string(mustJSON(t, body))), http.StatusOK)
}

func trackChoiceOutcome(t *testing.T, router http.Handler, publicKey, userID, eventType string) {
	t.Helper()
	body := map[string]any{
		"event_type": eventType,
		"user_id":    userID,
	}
	requireStatus(t, track(t, router, publicKey, string(mustJSON(t, body))), http.StatusOK)
}

func queryChoiceJSON(t *testing.T, router http.Handler, secretKey, q string) map[string]any {
	t.Helper()
	return decodeBody[map[string]any](t, query(t, router, secretKey, q, "json"), http.StatusOK)
}
