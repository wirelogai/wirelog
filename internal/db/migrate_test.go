package db

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitStatements(t *testing.T) {
	sql := `
		CREATE TABLE test (id UInt32);
		INSERT INTO test VALUES (1);

		;
		OPTIMIZE TABLE test FINAL;
	`
	stmts := splitStatements(sql)

	assert.Equal(t, []string{
		"CREATE TABLE test (id UInt32)",
		"INSERT INTO test VALUES (1)",
		"OPTIMIZE TABLE test FINAL",
	}, stmts)
}

func TestSplitStatements_Empty(t *testing.T) {
	stmts := splitStatements(" \n ; \n ; ")
	assert.Empty(t, stmts)
}

func TestCheckTablesKnowsWhatMigrationsLeaveBehind(t *testing.T) {
	t.Parallel()
	files := fstest.MapFS{
		"m/001.sql": {Data: []byte("CREATE TABLE IF NOT EXISTS events (id UInt8);\nCREATE TABLE old (id UInt8);\nCREATE MATERIALIZED VIEW copy TO events AS\nSELECT 1;")},
		"m/002.sql": {Data: []byte("DROP TABLE old;\nDROP VIEW IF EXISTS copy;\nCREATE MATERIALIZED VIEW copy TO events AS\nSELECT 2;")},
	}
	for name, test := range map[string]struct {
		applied string
		missing string
		have    []string
	}{
		"everything is there":                {applied: "001.sql,002.sql", have: []string{"events", "copy"}},
		"in any order":                       {applied: "002.sql,001.sql", have: []string{"copy", "events"}},
		"a table is gone":                    {applied: "001.sql,002.sql", have: []string{"copy"}, missing: "events"},
		"a view is gone":                     {applied: "001.sql,002.sql", have: []string{"events"}, missing: "copy"},
		"an upgrade was interrupted":         {applied: "001.sql", have: []string{"events"}},
		"a table is gone before an upgrade":  {applied: "001.sql", have: []string{"old", "copy"}, missing: "events"},
		"a newer version added its own file": {applied: "001.sql,002.sql,003.sql", have: []string{"events", "copy"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := checkTables(files, "m/", append(test.have, "_migrations"), func(applied *string) error {
				*applied = test.applied
				return nil
			})
			if test.missing == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrIncomplete)
			assert.ErrorContains(t, err, "("+test.missing+")")
		})
	}
}

func TestEveryViewIsExpected(t *testing.T) {
	t.Parallel()
	expected, err := expectedTables(chMigrations, "chmigrations/", []string{
		"001_init.sql", "002_promoted_page_fields.sql", "003_path_clean.sql", "004_choice_exposures.sql",
		"005_protected_properties.sql", "006_sessions_agg_merge_settings.sql",
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"events", "events_by_user", "events_by_user_mv", "device_user_map", "user_profiles",
		"sessions_agg", "sessions_agg_mv", "choice_exposures", "choice_exposures_mv",
	}, expected)
}
