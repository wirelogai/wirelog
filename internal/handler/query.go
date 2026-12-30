//nolint:goconst // Query response literals are public API field names and mode strings.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"wirelog/internal/db"
	"wirelog/internal/llmformat"
	"wirelog/internal/middleware"
	"wirelog/internal/policy"
	"wirelog/internal/query"
	"wirelog/internal/ratelimit"
	"wirelog/internal/service"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/go-chi/chi/v5"
)

const (
	queryTimeout      = 30 * time.Second
	usageMeterTimeout = 5 * time.Second
)

// QueryHandler handles analytics query requests using the pipe-based DSL.
type QueryHandler struct {
	// CH should be the read-only connection.
	CH          driver.Conn
	Usage       *service.UsageService
	PolicyCache *policy.Cache
	Limiter     *ratelimit.Limiter
	Answers     *Answers

	slots    querySlots
	metering sync.WaitGroup
	// LowMemory adapts SQL shapes and concurrency for instances below 1024 MB.
	LowMemory bool
}

// Wait blocks until queries that already ran have been counted.
func (h *QueryHandler) Wait() { h.metering.Wait() }

// QueryRequest represents the JSON body for a query API request.
type QueryRequest struct {
	Q      string `json:"q"`
	Format string `json:"format"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
}

// Handle parses, compiles, and executes a query, returning results in the requested format.
func (h *QueryHandler) Handle(w http.ResponseWriter, r *http.Request) {
	proj := middleware.ProjectFromCtx(r.Context())
	if proj == nil {
		http.Error(w, `{"error":"no project"}`, http.StatusUnauthorized)
		return
	}

	pol, err := h.PolicyCache.ForProject(r.Context(), proj.ID)
	if err != nil {
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return
	}

	if !pol.QueryEnabled {
		http.Error(w, `{"error":"query disabled"}`, http.StatusServiceUnavailable)
		return
	}

	if h.checkQueryRateLimit(w, r, pol, proj.ID) {
		return
	}

	req, ok := h.decodeQueryRequest(w, r, pol)
	if !ok {
		return
	}

	parsed, err := query.Parse(req.Q)
	if err != nil {
		writeQueryError(w, http.StatusBadRequest, "parse error: "+err.Error())
		return
	}

	contentType, body, err := h.answer(r, proj.ID, req, parsed)
	if err != nil {
		writeQueryFailure(w, proj.ID, err)
		return
	}
	release, err := h.Answers.hold(queryCaller(r, proj.ID), len(body))
	if err != nil {
		writeQueryFailure(w, proj.ID, err)
		return
	}
	defer release()
	w.Header().Set("Content-Type", contentType)
	if req.Format == "csv" {
		w.Header().Set("Content-Disposition", "attachment; filename=query_results.csv")
	}
	writeBytes(w, body)
}

// answer runs a query when a slot is free. The slot is free again before the
// answer is sent, so a slow reader doesn't hold it.
func (h *QueryHandler) answer(r *http.Request, projectID string, req QueryRequest, parsed *query.Query) (contentType string, body []byte, err error) {
	serverSlots := queriesAtOnce
	if h.LowMemory {
		serverSlots = queriesAtOnceLowMem
	}
	release, err := h.slots.acquireWithLimit(r.Context(), projectID, serverSlots)
	if err != nil {
		return "", nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
	defer cancel()

	if choice, ok := choiceResults(parsed); ok {
		packet, choiceErr := choice.run(ctx, h.CH, projectID, queryEnvironment(r))
		if errors.Is(choiceErr, service.ErrInvalidChoiceResultRequest) {
			return "", nil, &queryError{choiceErr.Error(), http.StatusBadRequest}
		}
		if choiceErr != nil {
			return "", nil, explainQueryError(ctx, choiceErr)
		}
		h.meterQueryUsage(r.Context(), projectID)
		if req.Format == "json" {
			return encodeAnswer(packet)
		}
		return "text/markdown; charset=utf-8", []byte(choicePacketMarkdown(packet)), nil
	}

	compiled, err := query.CompileWithOptions(parsed, projectID, req.Limit, req.Offset, query.CompileOptions{LowMemory: h.LowMemory})
	if err != nil {
		return "", nil, &queryError{"compile error: " + err.Error(), http.StatusBadRequest}
	}
	input, err := h.executeQuery(ctx, compiled, projectID)
	if err != nil {
		return "", nil, explainQueryError(ctx, err)
	}
	h.meterQueryUsage(r.Context(), projectID)
	input.Query = req.Q
	if fs, ok := parsed.Source.(*query.FunnelSource); ok {
		input.FunnelSteps = fs.Steps
	}
	return formatAnswer(req.Format, input)
}

// formatAnswer writes the query results in the requested format.
func formatAnswer(format string, input *llmformat.FormatInput) (contentType string, body []byte, err error) {
	switch format {
	case "json":
		return encodeAnswer(llmformat.ToJSON(withCanonicalMetricFields(input)))
	case "csv":
		contentType, body = "text/csv; charset=utf-8", []byte(llmformat.ToCSV(input))
	default:
		contentType, body = "text/markdown; charset=utf-8", []byte(llmformat.ToMarkdown(input))
	}
	if len(body) > maxResultBytes {
		return "", nil, errResultTooLarge
	}
	return contentType, body, nil
}

func encodeAnswer(v any) (contentType string, body []byte, err error) {
	body, err = json.Marshal(v)
	if err != nil {
		return "", nil, fmt.Errorf("encode answer: %w", err)
	}
	if len(body) > maxResultBytes {
		return "", nil, errResultTooLarge
	}
	return "application/json", append(body, '\n'), nil
}

func writeQueryFailure(w http.ResponseWriter, projectID string, err error) {
	known, ok := errors.AsType[*queryError](err)
	if !ok {
		log.Printf("query failed (project=%s): %q", projectID, db.LogText(err)) //nolint:gosec // quoted
		known = &queryError{"query failed", http.StatusInternalServerError}
	}
	if known.status == http.StatusTooManyRequests || known.status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
	}
	writeQueryError(w, known.status, known.message)
}

// queryCaller is who a project's limits count for. The web UI is counted apart, so
// that a program cannot use up the administrator's queries.
func queryCaller(r *http.Request, projectID string) string {
	if chi.URLParam(r, "projectID") != "" {
		return "query-ui:" + projectID
	}
	return "query:" + projectID
}

// checkQueryRateLimit checks rate limits and writes an error response if exceeded.
// Returns true if the request was rate-limited and should not proceed.
func (h *QueryHandler) checkQueryRateLimit(w http.ResponseWriter, r *http.Request, pol *policy.CompiledPolicy, projectID string) bool {
	key := queryCaller(r, projectID)
	wait := h.Limiter.Take(time.Now(),
		ratelimit.Check{Key: key, Window: time.Minute, Limit: pol.QueriesPerMinute},
		ratelimit.Check{Key: key, Window: time.Hour, Limit: pol.QueriesPerHour})
	if wait > 0 {
		middleware.TooMany(w, wait, "query rate limit exceeded")
	}
	return wait > 0
}

// decodeQueryRequest reads and validates the query request from the HTTP body.
// Returns the request and true on success, or writes an error and returns false.
func (h *QueryHandler) decodeQueryRequest(w http.ResponseWriter, r *http.Request, pol *policy.CompiledPolicy) (QueryRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, int64(pol.MaxRequestBytes))
	var req QueryRequest
	decErr := json.NewDecoder(r.Body).Decode(&req)
	if decErr != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](decErr); tooLarge {
			http.Error(w, `{"error":"payload too large"}`, http.StatusRequestEntityTooLarge)
			return req, false
		}
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return req, false
	}

	if req.Q == "" {
		http.Error(w, `{"error":"missing query"}`, http.StatusBadRequest)
		return req, false
	}

	if req.Format == "" {
		req.Format = "llm"
	}
	if req.Limit <= 0 {
		req.Limit = 100
	}
	if req.Limit > 10000 {
		req.Limit = 10000
	}
	return req, true
}

// executeQuery runs the compiled query against ClickHouse and reads its result.
func (h *QueryHandler) executeQuery(ctx context.Context, compiled *query.CompiledQuery, projectID string) (*llmformat.FormatInput, error) {
	ctx, cancel := context.WithCancel(ctx) // stops a query whose result is too large
	defer cancel()
	var scanned uint64
	chCtx := clickhouse.Context(
		ctx,
		clickhouse.WithSettings(clickHouseSettings(compiled)),
		clickhouse.WithProgress(func(progress *clickhouse.Progress) {
			scanned += progress.Rows
		}),
	)

	start := time.Now()
	rows, err := h.CH.Query(chCtx, compiled.SQL, db.Param("projectID", projectID))
	if err != nil {
		return nil, fmt.Errorf("run query: %w", err)
	}
	defer rows.Close()

	columns := rows.ColumnTypes()
	input := &llmformat.FormatInput{Mode: compiled.Mode, Columns: make([]string, len(columns))}
	for i, col := range columns {
		input.Columns[i] = col.Name()
	}
	var size resultSize
	var tooLarge error
	err = eachRow(rows, func(row map[string]any) {
		if tooLarge != nil {
			return
		}
		input.Rows = append(input.Rows, row)
		tooLarge = size.add(row)
		if tooLarge != nil {
			cancel()
		}
	})
	if tooLarge != nil {
		return nil, tooLarge
	}
	if err != nil {
		return nil, err
	}
	input.Total = len(input.Rows)
	input.ElapsedMs = time.Since(start).Milliseconds()
	input.RowsScanned = int64(min(scanned, uint64(math.MaxInt64)))
	return input, nil
}

// eachRow passes every result row to f as a map from column to value.
func eachRow(rows driver.Rows, f func(map[string]any)) error {
	columns := rows.ColumnTypes()
	for rows.Next() {
		values := make([]any, len(columns))
		for i, col := range columns {
			values[i] = reflect.New(col.ScanType()).Interface()
		}
		err := rows.Scan(values...)
		if err != nil {
			return fmt.Errorf("scan row: %w", err)
		}
		row := make(map[string]any, len(columns))
		for i, col := range columns {
			row[col.Name()] = reflect.ValueOf(values[i]).Elem().Interface()
		}
		f(row)
	}
	err := rows.Err()
	if err != nil {
		return fmt.Errorf("read rows: %w", err)
	}
	return nil
}

func clickHouseSettings(compiled *query.CompiledQuery) clickhouse.Settings {
	settings := clickhouse.Settings{"max_execution_time": 30}
	if compiled != nil && compiled.Hints.DisableSkipIndexesUnderFinal {
		settings["use_skip_indexes_if_final"] = 0
	}
	return settings
}

// meterQueryUsage counts a query without making the caller wait.
func (h *QueryHandler) meterQueryUsage(ctx context.Context, projectID string) {
	h.metering.Go(func() {
		meterCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageMeterTimeout)
		defer cancel()
		err := h.Usage.AddQuery(meterCtx, projectID)
		if err != nil {
			log.Printf("usage metering failed: %v", err)
		}
	})
}

func writeQueryError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	encodeJSON(w, map[string]string{"error": message})
}

var canonicalMetricNames = map[string]string{ //nolint:gochecknoglobals // Static lookup table for JSON compatibility aliases.
	"count":        "count",
	"unique_count": "unique",
	"total":        "sum",
	"average":      "avg",
	"min_value":    "min",
	"max_value":    "max",
	"median_value": "median",
	"p90":          "p90",
	"p95":          "p95",
	"p99":          "p99",
	"value":        "value",
}

func withCanonicalMetricFields(input *llmformat.FormatInput) *llmformat.FormatInput {
	if input == nil {
		return nil
	}
	if input.Mode == "formula" {
		return withCanonicalFormulaFields(input)
	}

	var metricCols []string
	for _, col := range input.Columns {
		if _, ok := canonicalMetricNames[col]; ok {
			metricCols = append(metricCols, col)
		}
	}
	if len(metricCols) != 1 {
		return input
	}

	metricCol := metricCols[0]
	metricName := canonicalMetricNames[metricCol]
	if metricCol == "value" && input.Mode == "formula" {
		metricName = "formula"
	}

	out := &llmformat.FormatInput{
		Query:       input.Query,
		Period:      input.Period,
		Mode:        input.Mode,
		Columns:     append([]string(nil), input.Columns...),
		FunnelSteps: append([]string(nil), input.FunnelSteps...),
		Metadata:    cloneMetadata(input.Metadata),
		Total:       input.Total,
		ElapsedMs:   input.ElapsedMs,
		RowsScanned: input.RowsScanned,
		Rows:        make([]map[string]any, len(input.Rows)),
	}

	for i, row := range input.Rows {
		if row == nil {
			out.Rows[i] = map[string]any{"metric": metricName}
			continue
		}
		copied := make(map[string]any, len(row)+2)
		maps.Copy(copied, row)
		if _, ok := copied["value"]; !ok {
			copied["value"] = row[metricCol]
		}
		copied["metric"] = metricName
		out.Rows[i] = copied
	}

	return out
}

func withCanonicalFormulaFields(input *llmformat.FormatInput) *llmformat.FormatInput {
	out := &llmformat.FormatInput{
		Query:       input.Query,
		Period:      input.Period,
		Mode:        input.Mode,
		FunnelSteps: append([]string(nil), input.FunnelSteps...),
		Metadata:    cloneMetadata(input.Metadata),
		Total:       input.Total,
		ElapsedMs:   input.ElapsedMs,
		RowsScanned: input.RowsScanned,
		Rows:        make([]map[string]any, len(input.Rows)),
	}
	for _, col := range input.Columns {
		if isFormulaInternalMetricColumn(col) {
			continue
		}
		out.Columns = append(out.Columns, col)
	}
	if !slices.Contains(out.Columns, "value") {
		out.Columns = append(out.Columns, "value")
	}
	for i, row := range input.Rows {
		copied := make(map[string]any, len(out.Columns)+1)
		for _, col := range out.Columns {
			if row != nil {
				copied[col] = row[col]
			}
		}
		copied["metric"] = "formula"
		out.Rows[i] = copied
	}
	return out
}

// choiceQuery is a choice source with a results stage, which the choice service
// answers instead of the compiler.
type choiceQuery struct{ key, conversionEvent, unit, window string }

func choiceResults(parsed *query.Query) (choiceQuery, bool) {
	src, ok := parsed.Source.(*query.ChoiceSource)
	if !ok {
		return choiceQuery{}, false
	}
	choice := choiceQuery{key: src.Key, window: "7d"}
	for _, stage := range parsed.Stages {
		switch st := stage.(type) {
		case *query.ResultsStage:
			choice.conversionEvent = st.MetricKey
		case *query.WindowStage:
			choice.window = st.Duration
		case *query.UnitStage:
			choice.unit = st.Unit
		}
	}
	return choice, choice.conversionEvent != ""
}

func (c *choiceQuery) run(ctx context.Context, ch driver.Conn, projectID, environment string) (*service.ChoiceResultPacket, error) {
	results := &service.ChoiceResultsService{CH: ch}
	// Conversion outcomes filter an exact event_type on events FINAL.
	ctx = clickhouse.Context(ctx, clickhouse.WithSettings(clickHouseSettings(&query.CompiledQuery{
		Hints: query.ExecutionHints{DisableSkipIndexesUnderFinal: true},
	})))
	packet, err := results.Results(ctx, projectID, environment, c.key, c.conversionEvent, c.unit, c.window)
	if err != nil {
		return nil, fmt.Errorf("choice results: %w", err)
	}
	return packet, nil
}

func queryEnvironment(r *http.Request) string {
	if env := r.URL.Query().Get("env"); env != "" {
		return env
	}
	return "production"
}

func choicePacketMarkdown(packet *service.ChoiceResultPacket) string {
	var b strings.Builder
	b.WriteString("# Choice results\n\n")
	fmt.Fprintf(&b, "- choice: %s\n", llmformat.MarkdownCode(packet.ChoiceKey))
	fmt.Fprintf(&b, "- conversion: %s\n", llmformat.MarkdownCode(packet.ConversionEvent))
	fmt.Fprintf(&b, "- window: %s\n", llmformat.MarkdownCode(packet.Window))
	if packet.Unit != "" {
		fmt.Fprintf(&b, "- unit: %s\n", llmformat.MarkdownCode(packet.Unit))
	}
	fmt.Fprintf(&b, "- decision_status: %s\n", llmformat.MarkdownCode(packet.DecisionStatus))
	fmt.Fprintf(&b, "- srm: %s\n", llmformat.MarkdownCode(packet.Diagnostics.SRM))
	fmt.Fprintf(&b, "- variant_jumping: %s\n", llmformat.MarkdownCode(packet.Diagnostics.VariantJumping))
	fmt.Fprintf(&b, "- sample_size: %s\n", llmformat.MarkdownCode(packet.Diagnostics.SampleSize))
	fmt.Fprintf(&b, "- missing_outcomes: %s\n", llmformat.MarkdownCode(packet.Diagnostics.MissingOutcomes))
	if len(packet.Warnings) > 0 {
		b.WriteString("\nWarnings: ")
		b.WriteString(strings.Join(packet.Warnings, ", "))
		b.WriteString("\n")
	}
	b.WriteString("\n## Variants\n\n")
	b.WriteString("| variant | exposures | conversions | conversion_rate |\n")
	b.WriteString("|---|---:|---:|---:|\n")
	for _, variant := range packet.Variants {
		fmt.Fprintf(&b, "| %s | %d | %d | %.4f |\n",
			llmformat.MarkdownText(variant.VariantKey),
			variant.Exposures,
			variant.Conversions,
			variant.ConversionRate)
	}
	if len(packet.Comparisons) > 0 {
		b.WriteString("\n## Comparisons\n\n")
		b.WriteString("| variant | control | absolute_lift | relative_lift | p_value | p_value_adjusted | significant |\n")
		b.WriteString("|---|---|---:|---:|---:|---:|---|\n")
		for _, comparison := range packet.Comparisons {
			fmt.Fprintf(&b, "| %s | %s | %.4f | %.4f | %.4f | %.4f | %t |\n",
				llmformat.MarkdownText(comparison.VariantKey),
				llmformat.MarkdownText(comparison.ControlKey),
				comparison.LiftAbsolute,
				comparison.LiftRelative,
				comparison.PValue,
				comparison.PValueAdjusted,
				comparison.Significant)
		}
	}
	return b.String()
}

func isFormulaInternalMetricColumn(col string) bool {
	if len(col) < 2 || col[0] != 'm' {
		return false
	}
	for _, r := range col[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func cloneMetadata(metadata map[string]any) map[string]any {
	if len(metadata) == 0 {
		return nil
	}
	out := make(map[string]any, len(metadata))
	maps.Copy(out, metadata)
	return out
}
