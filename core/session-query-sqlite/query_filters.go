// Filter compilation: turns SessionResultFilter + SessionEventResultFilter
// into parameterized SQL WHERE clauses + ordered bindings. AND across
// clauses; OR within a clause's values list.
//
// Compiles cleanly with assertFts5OuterPredicateCount — SQLite's planner
// budget drops performance sharply past ~14 outer predicates. dsh parity.

package sessionquerysqlite

import (
	"fmt"
	"strings"
)

// buildSessionWhere compiles logical-session filters into a single
// ANDed WHERE fragment. Returns "" when no filters apply (caller must
// not insert WHERE "" which is invalid SQL).
func buildSessionWhere(filters []SessionResultFilter, eventFilters []SessionEventResultFilter) (string, []any, error) {
	var clauses []string
	var params []any
	for _, f := range filters {
		switch f.Kind {
		case "id":
			if err := addList(&clauses, &params, "session_id", stringValues(f.Values)); err != nil {
				return "", nil, err
			}
		case "cwd":
			if err := addNullableList(&clauses, &params, "cwd", f.Values); err != nil {
				return "", nil, err
			}
		case "parent":
			if err := addNullableList(&clauses, &params, "parent_session", f.Values); err != nil {
				return "", nil, err
			}
		case "created-at":
			if f.From != nil {
				clauses = append(clauses, "CAST(created_at AS INTEGER) >= ?")
				params = append(params, *f.From)
			}
			if f.To != nil {
				clauses = append(clauses, "CAST(created_at AS INTEGER) <= ?")
				params = append(params, *f.To)
			}
		case "availability":
			values := dedupStrings(f.Values)
			if len(values) == 0 {
				clauses = append(clauses, "0")
			} else if len(values) == 1 {
				switch values[0] {
				case "live":
					clauses = append(clauses, "live = 1")
				case "persisted":
					clauses = append(clauses, "persisted = 1")
				default:
					return "", nil, &SessionQueryError{
						Code:    CodeInvalidFilter,
						Message: fmt.Sprintf("session availability filter contains unknown value %q", values[0]),
					}
				}
			} else {
				var parts []string
				for _, v := range values {
					switch v {
					case "live":
						parts = append(parts, "live = 1")
					case "persisted":
						parts = append(parts, "persisted = 1")
					default:
						return "", nil, &SessionQueryError{
							Code:    CodeInvalidFilter,
							Message: fmt.Sprintf("session availability filter contains unknown value %q", v),
						}
					}
				}
				clauses = append(clauses, "("+strings.Join(parts, " OR ")+")")
			}
		default:
			return "", nil, &SessionQueryError{
				Code:    CodeInvalidFilter,
				Message: fmt.Sprintf("session filter contains unknown kind %q", f.Kind),
			}
		}
	}
	for _, f := range eventFilters {
		clause, sub, err := buildEventWhereClause(f)
		if err != nil {
			return "", nil, err
		}
		if clause != "" {
			clauses = append(clauses, clause)
			params = append(params, sub...)
		}
	}
	if err := assertFts5OuterPredicateCount(len(clauses)); err != nil {
		return "", nil, err
	}
	return strings.Join(clauses, " AND "), params, nil
}

// buildEventWhere compiles within-session event filters.
func buildEventWhere(filters []SessionEventResultFilter) (string, []any, error) {
	var clauses []string
	var params []any
	for _, f := range filters {
		clause, sub, err := buildEventWhereClause(f)
		if err != nil {
			return "", nil, err
		}
		if clause != "" {
			clauses = append(clauses, clause)
			params = append(params, sub...)
		}
	}
	if err := assertFts5OuterPredicateCount(len(clauses)); err != nil {
		return "", nil, err
	}
	return strings.Join(clauses, " AND "), params, nil
}

// buildEventWhereClause compiles one event filter. Returns "" when the
// filter is a no-op (e.g. seq with neither From nor To set).
func buildEventWhereClause(f SessionEventResultFilter) (string, []any, error) {
	switch f.Kind {
	case "seq":
		var clauses []string
		var params []any
		if f.From != nil {
			clauses = append(clauses, "CAST(seq AS INTEGER) >= ?")
			params = append(params, *f.From)
		}
		if f.To != nil {
			clauses = append(clauses, "CAST(seq AS INTEGER) <= ?")
			params = append(params, *f.To)
		}
		if len(clauses) == 0 {
			return "", nil, nil
		}
		return strings.Join(clauses, " AND "), params, nil
	case "time":
		var clauses []string
		var params []any
		if f.From != nil {
			clauses = append(clauses, "CAST(time AS INTEGER) >= ?")
			params = append(params, *f.From)
		}
		if f.To != nil {
			clauses = append(clauses, "CAST(time AS INTEGER) <= ?")
			params = append(params, *f.To)
		}
		if len(clauses) == 0 {
			return "", nil, nil
		}
		return strings.Join(clauses, " AND "), params, nil
	case "type":
		if err := addList(&[]string{}, &[]any{}, "type", f.Values); err != nil {
			return "", nil, err
		}
		// Re-do via direct path so the clauses/params are returned.
		clauses, params := buildInListClause("type", f.Values)
		return clauses, params, nil
	case "surface":
		clauses, params := buildInListClause("surface", f.Values)
		return clauses, params, nil
	case "text":
		return "", nil, &SessionQueryError{
			Code:    CodeInvalidFilter,
			Message: "session-search metadata filters do not accept text clauses",
		}
	default:
		return "", nil, &SessionQueryError{
			Code:    CodeInvalidFilter,
			Message: fmt.Sprintf("event filter contains unknown kind %q", f.Kind),
		}
	}
}

// buildInListClause is the simple "col IN (?, ?, ?)" builder used by
// both addList and addNullableList for the non-nullable case.
func buildInListClause(column string, values []string) (string, []any) {
	if len(values) == 0 {
		return "0", nil
	}
	placeholders := make([]string, len(values))
	params := make([]any, len(values))
	for i, v := range values {
		placeholders[i] = "?"
		params[i] = v
	}
	return fmt.Sprintf("%s IN (%s)", column, strings.Join(placeholders, ", ")), params
}

// addList appends "col IN (?, ?, ?)" — or "0" when values is empty.
func addList(clauses *[]string, params *[]any, column string, values []string) error {
	sqlText, sub := buildInListClause(column, values)
	*clauses = append(*clauses, sqlText)
	*params = append(*params, sub...)
	return nil
}

// addNullableList handles a list that may include the sentinel "null"
// string to mean a NULL column match. dsh parity.
func addNullableList(clauses *[]string, params *[]any, column string, values []string) error {
	if len(values) == 0 {
		*clauses = append(*clauses, "0")
		return nil
	}
	var nonNull []string
	hasNull := false
	for _, v := range values {
		if v == "null" {
			hasNull = true
			continue
		}
		nonNull = append(nonNull, v)
	}
	var parts []string
	if len(nonNull) > 0 {
		sqlText, sub := buildInListClause(column, nonNull)
		parts = append(parts, sqlText)
		*params = append(*params, sub...)
	}
	if hasNull {
		parts = append(parts, fmt.Sprintf("%s IS NULL", column))
	}
	if len(parts) == 0 {
		*clauses = append(*clauses, "0")
		return nil
	}
	*clauses = append(*clauses, "("+strings.Join(parts, " OR ")+")")
	return nil
}

// stringValues coerces a generic to []string for IN-list bindings.
func stringValues(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// dedupStrings removes duplicates from a string slice while preserving
// order.
func dedupStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// assertFts5OuterPredicateCount rejects when the compiled predicate
// count exceeds SQLite FTS5's planner budget.
const fts5OuterPredicateLimit = 14

func assertFts5OuterPredicateCount(n int) error {
	if n > fts5OuterPredicateLimit {
		return &SessionQueryError{
			Code:    CodeInvalidFilter,
			Message: fmt.Sprintf("session-search request exceeds the supported SQLite FTS5 outer-predicate budget of %d; reduce filters", fts5OuterPredicateLimit),
		}
	}
	return nil
}

// normalizeSessionRequest validates a SessionSearchRequest.
func normalizeSessionRequest(req SessionSearchRequest, limits QueryLimits) (NormalizedSessionRequest, error) {
	query, err := normalizeQuery(req.Query)
	if err != nil {
		return NormalizedSessionRequest{}, err
	}
	limit, err := normalizeLimit(req.Limit, limits)
	if err != nil {
		return NormalizedSessionRequest{}, err
	}
	return NormalizedSessionRequest{
		Query:          query,
		SessionFilters: req.SessionFilters,
		EventFilters:   req.EventFilters,
		Limit:          limit,
		Cursor:         req.Cursor,
	}, nil
}

// normalizeEventRequest validates a within-session request.
func normalizeEventRequest(req SessionEventSearchRequest, limits QueryLimits) (NormalizedEventRequest, error) {
	if req.SessionID == "" {
		return NormalizedEventRequest{}, &SessionQueryError{
			Code:    CodeInvalidFilter,
			Message: "session-search session id must be text",
		}
	}
	query, err := normalizeQuery(req.Query)
	if err != nil {
		return NormalizedEventRequest{}, err
	}
	limit, err := normalizeLimit(req.Limit, limits)
	if err != nil {
		return NormalizedEventRequest{}, err
	}
	return NormalizedEventRequest{
		SessionID: req.SessionID,
		Query:     query,
		Filters:   req.Filters,
		Limit:     limit,
		Cursor:    req.Cursor,
	}, nil
}

// normalizeQuery trims, collapses whitespace, rejects empty + NUL.
func normalizeQuery(value string) (string, error) {
	if value == "" {
		return "", &SessionQueryError{
			Code:    CodeInvalidQuery,
			Message: "session-search query must be text",
		}
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", &SessionQueryError{
			Code:    CodeInvalidQuery,
			Message: "session-search query must contain non-whitespace text",
		}
	}
	if strings.Contains(trimmed, "\x00") {
		return "", &SessionQueryError{
			Code:    CodeInvalidQuery,
			Message: "session-search query must not contain NUL",
		}
	}
	var sb strings.Builder
	prevSpace := false
	for _, r := range trimmed {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			if prevSpace {
				continue
			}
			prevSpace = true
			sb.WriteByte(' ')
			continue
		}
		prevSpace = false
		sb.WriteRune(r)
	}
	return sanitizeFTSText(sb.String()), nil
}

// sanitizeFTSText strips the FTS5 highlight markers from input text.
func sanitizeFTSText(s string) string {
	r := strings.NewReplacer(
		"﷐", "�",
		"﷑", "�",
		"\x00", "�",
	)
	return r.Replace(s)
}

// normalizeLimit applies default + max bounds and validates.
func normalizeLimit(value int, limits QueryLimits) (int, error) {
	limit := value
	if limit <= 0 {
		limit = limits.DefaultLimit
	}
	maxLimit := limits.MaxLimit
	if maxLimit > MaxSearchPageLimit {
		maxLimit = MaxSearchPageLimit
	}
	if limit < 1 || limit > maxLimit {
		return 0, &SessionQueryError{
			Code:    CodeInvalidLimit,
			Message: fmt.Sprintf("session-search limit must be an integer between 1 and %d", maxLimit),
		}
	}
	return limit, nil
}
