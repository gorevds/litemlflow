package store

import (
	"math"
	"strconv"
	"strings"
)

// Filter grammar shared by the run, experiment, registered-model and
// model-version search endpoints. It is the MLflow search syntax:
//
//	filter    := predicate ( AND predicate )*
//	predicate := field op value
//	           | field [NOT] IN ( value, ... )
//	           | field BETWEEN number AND number
//	op        := = | != | < | <= | > | >= | LIKE | ILIKE
//	field     := [entity.]key      (key may be quoted: params.`my key`)
//	value     := 'text' | "text" | bare word(s)
//
// A quote inside a quoted value is escaped by doubling it. OR and grouping
// parentheses are not part of the MLflow grammar and are rejected.
//
// Values never reach the SQL text: every resolver below emits '?' and returns
// the value as a bind argument.

type filterTokKind int

const (
	tokWord   filterTokKind = iota
	tokString               // '...' or "..."
	tokIdent                // `...`
	tokOp
	tokPunct // ( ) ,
)

type filterTok struct {
	kind   filterTokKind
	text   string // unescaped content for quoted tokens
	spaced bool   // preceded by whitespace (or start of input)
}

func (t filterTok) isWord(w string) bool {
	return t.kind == tokWord && strings.EqualFold(t.text, w)
}

// filterPredicate is one parsed comparison. op is upper-case; BETWEEN carries
// two values and [NOT] IN one or more.
type filterPredicate struct {
	field  string
	op     string
	values []string
}

func tokenizeFilter(s string) ([]filterTok, error) {
	var out []filterTok
	spaced := true
	for i := 0; i < len(s); {
		ch := s[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			spaced = true
			i++
			continue
		case ch == '\'' || ch == '"' || ch == '`':
			var b strings.Builder
			j := i + 1
			closed := false
			for j < len(s) {
				if s[j] == ch {
					if j+1 < len(s) && s[j+1] == ch {
						b.WriteByte(ch)
						j += 2
						continue
					}
					closed = true
					break
				}
				b.WriteByte(s[j])
				j++
			}
			if !closed {
				return nil, invalidFilter("unterminated %c quote", ch)
			}
			kind := tokString
			if ch == '`' {
				kind = tokIdent
			}
			out = append(out, filterTok{kind, b.String(), spaced})
			i = j + 1
		case ch == '(' || ch == ')' || ch == ',':
			out = append(out, filterTok{tokPunct, string(ch), spaced})
			i++
		case ch == '=' || ch == '<' || ch == '>' || (ch == '!' && i+1 < len(s) && s[i+1] == '='):
			n := 1
			if ch != '=' && i+1 < len(s) && s[i+1] == '=' {
				n = 2
			}
			out = append(out, filterTok{tokOp, s[i : i+n], spaced})
			i += n
		default:
			j := i
			for j < len(s) && !strings.ContainsRune(" \t\n\r'\"`(),=<>", rune(s[j])) &&
				(s[j] != '!' || j+1 >= len(s) || s[j+1] != '=') {
				j++
			}
			out = append(out, filterTok{tokWord, s[i:j], spaced})
			i = j
		}
		spaced = false
	}
	return out, nil
}

// joinToks reassembles tokens into text, keeping one space where the source
// had whitespace, so an unquoted `metrics.f1 (macro)` still names its key.
func joinToks(toks []filterTok) string {
	var b strings.Builder
	for i, t := range toks {
		if i > 0 && t.spaced {
			b.WriteByte(' ')
		}
		b.WriteString(t.text)
	}
	return b.String()
}

// parseFilter parses an AND-joined filter. An empty filter yields no
// predicates.
func parseFilter(s string) ([]filterPredicate, error) {
	toks, err := tokenizeFilter(s)
	if err != nil {
		return nil, err
	}
	var preds []filterPredicate
	for len(toks) > 0 {
		p, rest, err := parseFilterPredicate(toks)
		if err != nil {
			return nil, err
		}
		preds = append(preds, p)
		if len(rest) == 0 {
			break
		}
		// parseFilterPredicate only stops early at an AND.
		toks = rest[1:]
		if len(toks) == 0 {
			return nil, invalidFilter("trailing AND")
		}
	}
	return preds, nil
}

func parseFilterPredicate(toks []filterTok) (filterPredicate, []filterTok, error) {
	var p filterPredicate
	// Field: everything up to the operator.
	i := 0
	for ; i < len(toks); i++ {
		t := toks[i]
		if t.kind == tokOp {
			break
		}
		if t.isWord("AND") || t.isWord("OR") {
			return p, nil, invalidFilter("expected a comparison before %q", t.text)
		}
		if i > 0 && t.spaced && (t.isWord("LIKE") || t.isWord("ILIKE") || t.isWord("BETWEEN") || t.isWord("IN") ||
			(t.isWord("NOT") && i+1 < len(toks) && toks[i+1].isWord("IN"))) {
			break
		}
	}
	p.field = strings.TrimSpace(joinToks(toks[:i]))
	if i == len(toks) {
		return p, nil, invalidFilter("unable to parse predicate %q (expected: field operator value)", p.field)
	}
	if p.field == "" {
		return p, nil, invalidFilter("missing field name before %q", toks[i].text)
	}
	p.op = strings.ToUpper(toks[i].text)
	i++
	if p.op == "NOT" {
		p.op = "NOT IN"
		i++
	}
	rest := toks[i:]

	switch p.op {
	case "IN", "NOT IN":
		return parseFilterList(p, rest)
	case "BETWEEN":
		lo, rest, err := parseFilterValue(p, rest)
		if err != nil {
			return p, nil, err
		}
		if len(rest) == 0 {
			return p, nil, invalidFilter("BETWEEN predicate missing AND")
		}
		hi, rest, err := parseFilterValue(p, rest[1:])
		if err != nil {
			return p, nil, err
		}
		p.values = []string{lo, hi}
		return p, rest, nil
	}
	v, rest, err := parseFilterValue(p, rest)
	if err != nil {
		return p, nil, err
	}
	p.values = []string{v}
	return p, rest, nil
}

// parseFilterValue reads one scalar and returns the tokens from the next AND
// onwards (or none).
func parseFilterValue(p filterPredicate, toks []filterTok) (string, []filterTok, error) {
	n := 0
	quoted := false
	for n < len(toks) && !toks[n].isWord("AND") {
		quoted = quoted || toks[n].kind == tokString || toks[n].kind == tokIdent
		if n > 0 && toks[n].isWord("OR") {
			return "", nil, invalidFilter("OR is not supported; only AND can join conditions")
		}
		n++
	}
	if n == 0 {
		return "", nil, invalidFilter("missing value after %s %s", p.field, p.op)
	}
	if quoted && n > 1 {
		return "", nil, invalidFilter("unexpected text around the quoted value of %s", p.field)
	}
	return joinToks(toks[:n]), toks[n:], nil
}

func parseFilterList(p filterPredicate, toks []filterTok) (filterPredicate, []filterTok, error) {
	if len(toks) == 0 || toks[0].kind != tokPunct || toks[0].text != "(" {
		return p, nil, invalidFilter("%s must be followed by a parenthesised list", p.op)
	}
	i := 1
	for {
		start := i
		for i < len(toks) && toks[i].kind != tokPunct {
			i++
		}
		if i == len(toks) {
			return p, nil, invalidFilter("%s predicate missing closing ')'", p.op)
		}
		if i == start {
			return p, nil, invalidFilter("%s predicate has an empty value", p.op)
		}
		p.values = append(p.values, joinToks(toks[start:i]))
		closing := toks[i].text == ")"
		if !closing && toks[i].text != "," {
			return p, nil, invalidFilter("unexpected %q in %s list", toks[i].text, p.op)
		}
		i++
		if closing {
			break
		}
	}
	if i < len(toks) && !toks[i].isWord("AND") {
		return p, nil, invalidFilter("unexpected %q after %s list", toks[i].text, p.op)
	}
	return p, toks[i:], nil
}

// ---- predicate → SQL --------------------------------------------------------

// compileFilter parses f and joins the SQL produced by resolve for each
// predicate.
func compileFilter(f string, resolve func(filterPredicate) (string, []any, error)) (string, []any, error) {
	preds, err := parseFilter(f)
	if err != nil {
		return "", nil, err
	}
	if len(preds) == 0 {
		return "1=1", nil, nil
	}
	parts := make([]string, 0, len(preds))
	var args []any
	for _, p := range preds {
		clause, cargs, err := resolve(p)
		if err != nil {
			return "", nil, err
		}
		parts = append(parts, clause)
		args = append(args, cargs...)
	}
	return strings.Join(parts, " AND "), args, nil
}

// textCompare renders p against a text column.
func textCompare(col string, p filterPredicate) (string, []any, error) {
	args := make([]any, len(p.values))
	for i, v := range p.values {
		args[i] = v
	}
	switch p.op {
	case "IN", "NOT IN":
		marks := strings.TrimRight(strings.Repeat("?,", len(args)), ",")
		return col + " " + p.op + " (" + marks + ")", args, nil
	case "BETWEEN":
		return "", nil, invalidFilter("BETWEEN on unsupported field %q (numeric fields only)", p.field)
	case "ILIKE":
		// SQLite's LIKE is already case-insensitive for ASCII.
		return col + " LIKE ?", args, nil
	}
	return col + " " + p.op + " ?", args, nil
}

// numericCompare renders p against a numeric column.
func numericCompare(col string, p filterPredicate) (string, []any, error) {
	if p.op == "LIKE" || p.op == "ILIKE" {
		return "", nil, invalidFilter("%s is not supported on numeric field %q", p.op, p.field)
	}
	args := make([]any, len(p.values))
	for i, v := range p.values {
		n, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(n) {
			return "", nil, invalidFilter("%s must be compared with a number, got %q", p.field, v)
		}
		args[i] = n
	}
	switch p.op {
	case "IN", "NOT IN":
		marks := strings.TrimRight(strings.Repeat("?,", len(args)), ",")
		return col + " " + p.op + " (" + marks + ")", args, nil
	case "BETWEEN":
		return col + " BETWEEN ? AND ?", args, nil
	}
	return col + " " + p.op + " ?", args, nil
}

// paramCompare renders p against a params.value column. Params are stored as
// text, but an ordering comparison with a number is meant numerically: as
// text, '9' > '10' and '1e-3' > '0.01'.
func paramCompare(p filterPredicate) (string, []any, error) {
	ordering := p.op == "BETWEEN" || p.op[0] == '<' || p.op[0] == '>'
	if ordering {
		if clause, args, err := numericCompare("CAST(value AS REAL)", p); err == nil {
			// The GLOB keeps non-numeric text, which casts to 0, out of the match.
			return "value GLOB ? AND " + clause, append([]any{"[-+.0-9]*"}, args...), nil
		}
	}
	return textCompare("value", p)
}

// splitEntity separates "params.lr" into its canonical entity and key. A bare
// name is an attribute. ok is false for an unknown entity.
func splitEntity(field string) (entity, key string, ok bool) {
	prefix, rest, found := strings.Cut(field, ".")
	if !found {
		return "attribute", field, true
	}
	switch strings.ToLower(prefix) {
	case "metric", "metrics":
		return "metric", rest, true
	case "param", "params", "parameter", "parameters":
		return "param", rest, true
	case "tag", "tags":
		return "tag", rest, true
	case "attribute", "attributes", "attr", "run":
		return "attribute", rest, true
	}
	return "", "", false
}

// runAttrColumn maps an MLflow run attribute (or one of its documented
// aliases) to a runs column. numeric reports the comparison type.
func runAttrColumn(key string) (col string, numeric, ok bool) {
	switch strings.ToLower(key) {
	case "status":
		return "status", false, true
	case "run_id", "run id", "run_uuid":
		return "id", false, true
	case "run_name", "run name":
		return "name", false, true
	case "user_id":
		return "user_id", false, true
	case "artifact_uri":
		return "artifact_uri", false, true
	case "start_time", "created":
		return "start_time", true, true
	case "end_time":
		return "end_time", true, true
	}
	return "", false, false
}

// parseRunFilter compiles a runs/search filter to a WHERE clause on runs.
func parseRunFilter(f string) (string, []any, error) {
	return compileFilter(f, func(p filterPredicate) (string, []any, error) {
		entity, key, ok := splitEntity(p.field)
		if !ok {
			return "", nil, invalidFilter("unsupported field %q (use metrics., params., tags. or attributes.)", p.field)
		}
		if key == "" {
			return "", nil, invalidFilter("empty key in %q", p.field)
		}
		var clause string
		var args []any
		var err error
		switch entity {
		case "metric":
			clause, args, err = numericCompare("value", p)
			// metrics_latest holds the most recent observation per (run, key).
			clause = "id IN (SELECT run_id FROM metrics_latest WHERE key = ? AND " + clause + ")"
		case "param":
			clause, args, err = paramCompare(p)
			clause = "id IN (SELECT run_id FROM params WHERE key = ? AND " + clause + ")"
		case "tag":
			clause, args, err = textCompare("value", p)
			clause = "id IN (SELECT run_id FROM tags WHERE key = ? AND " + clause + ")"
		default:
			col, numeric, ok := runAttrColumn(key)
			if !ok {
				return "", nil, invalidFilter("unsupported attribute %q (for a logged key write metrics.%s, params.%s or tags.%s)", key, key, key, key)
			}
			if numeric {
				return numericCompare(col, p)
			}
			clause, args, err := textCompare(col, p)
			if err == nil && (p.op == "!=" || p.op == "NOT IN") && (col == "name" || col == "user_id") {
				// An unnamed run is not called 'x'; SQL's NULL != 'x' would drop it.
				clause = "(" + col + " IS NULL OR " + clause + ")"
			}
			return clause, args, err
		}
		if err != nil {
			return "", nil, err
		}
		return clause, append([]any{key}, args...), nil
	})
}

// parseExperimentFilter compiles an experiments/search filter.
func parseExperimentFilter(f string) (string, []any, error) {
	return compileFilter(f, func(p filterPredicate) (string, []any, error) {
		entity, key, ok := splitEntity(p.field)
		if ok && entity == "tag" && key != "" {
			clause, args, err := textCompare("value", p)
			if err != nil {
				return "", nil, err
			}
			return "id IN (SELECT experiment_id FROM experiment_tags WHERE key = ? AND " + clause + ")",
				append([]any{key}, args...), nil
		}
		if ok && entity == "attribute" {
			switch strings.ToLower(key) {
			case "name":
				return textCompare("name", p)
			case "creation_time", "last_update_time":
				return numericCompare(strings.ToLower(key), p)
			}
		}
		return "", nil, invalidFilter("unsupported experiment field %q (use name, creation_time, last_update_time or tags.X)", p.field)
	})
}

// promptMarkerTag is the tag MLflow 3.x clients add to every registry search
// (`tag.mlflow.prompt.is_prompt != 'true'`) to hide prompts. Prompts are never
// stored as registered models here, so the exclusion is always satisfied —
// whereas ordinary tag semantics would drop every model without the tag.
const promptMarkerTag = "mlflow.prompt.is_prompt"

// parseRegistryFilter compiles a registered-models/search filter.
func parseRegistryFilter(workspaceID, f string) (string, []any, error) {
	return compileFilter(f, func(p filterPredicate) (string, []any, error) {
		entity, key, ok := splitEntity(p.field)
		if ok && entity == "tag" && key != "" {
			if key == promptMarkerTag && p.op == "!=" {
				return "1=1", nil, nil
			}
			clause, args, err := textCompare("value", p)
			if err != nil {
				return "", nil, err
			}
			return "name IN (SELECT name FROM registered_model_tags WHERE workspace_id = ? AND key = ? AND " + clause + ")",
				append([]any{workspaceID, key}, args...), nil
		}
		if ok && entity == "attribute" && strings.EqualFold(key, "name") {
			return textCompare("name", p)
		}
		return "", nil, invalidFilter("unsupported registered model field %q (use name or tags.X)", p.field)
	})
}

// parseModelVersionFilter compiles a model-versions/search filter.
func parseModelVersionFilter(workspaceID, f string) (string, []any, error) {
	return compileFilter(f, func(p filterPredicate) (string, []any, error) {
		entity, key, ok := splitEntity(p.field)
		if ok && entity == "tag" && key != "" {
			if key == promptMarkerTag && p.op == "!=" {
				return "1=1", nil, nil
			}
			clause, args, err := textCompare("value", p)
			if err != nil {
				return "", nil, err
			}
			return "(name, version) IN (SELECT name, version FROM model_version_tags WHERE workspace_id = ? AND key = ? AND " + clause + ")",
				append([]any{workspaceID, key}, args...), nil
		}
		if ok && entity == "attribute" {
			switch strings.ToLower(key) {
			case "name":
				return textCompare("name", p)
			case "run_id":
				return textCompare("run_id", p)
			case "source_path":
				return textCompare("source", p)
			case "version_number":
				return numericCompare("version", p)
			}
		}
		return "", nil, invalidFilter("unsupported model version field %q (use name, run_id, source_path, version_number or tags.X)", p.field)
	})
}

// parseOrderBy splits one order_by entry ("metrics.`val acc` DESC") into its
// unquoted field and direction. Blank input yields an empty field.
func parseOrderBy(s string) (field string, desc bool, err error) {
	toks, err := tokenizeFilter(s)
	if err != nil {
		return "", false, err
	}
	if n := len(toks); n > 1 && toks[n-1].spaced {
		switch {
		case toks[n-1].isWord("DESC"):
			desc = true
			toks = toks[:n-1]
		case toks[n-1].isWord("ASC"):
			toks = toks[:n-1]
		default:
			return "", false, invalidFilter("invalid order_by direction %q", toks[n-1].text)
		}
	}
	return joinToks(toks), desc, nil
}

// escapeLike escapes LIKE wildcards in user text for use with ESCAPE '\'.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
