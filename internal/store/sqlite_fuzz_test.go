package store

// Fuzz tests for the filter/predicate parsers.
//
// Run as regular unit tests (seed corpus only):
//
//	go test -count=1 ./internal/store/
//
// Run with fuzzing for a fixed duration:
//
//	go test -fuzz=FuzzParseFilter           -fuzztime=60s ./internal/store/
//	go test -fuzz=FuzzParseRunFilter        -fuzztime=60s ./internal/store/
//	go test -fuzz=FuzzParseExperimentFilter -fuzztime=60s ./internal/store/
//
// See docs/contributing-fuzz.md for extended guidance.

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// noUnescapedQuote verifies that the returned SQL clause does not contain a
// bare single-quote character.
//
// The parser functions produce parameterised SQL: all user-supplied values are
// passed as '?' bind parameters, never interpolated into the clause string
// directly. A single-quote in the generated clause would indicate user input
// leaked into the SQL structure, which is a potential injection vector.
func noUnescapedQuote(t testing.TB, clause string) {
	t.Helper()
	if strings.ContainsRune(clause, '\'') {
		t.Errorf("generated SQL clause contains bare single-quote: %q", clause)
	}
}

// FuzzParseRunFilter exercises the compound-filter parser (AND-joined clauses).
func FuzzParseRunFilter(f *testing.F) {
	seeds := []string{
		"status = 'FINISHED'",
		"params.lr > 0.01 AND metrics.loss < 0.5",
		"metrics.acc BETWEEN 0 AND 1 AND tags.stage = 'prod'",
		"attributes.run_id IN ('a','b') AND params.model = 'gpt2'",
		"metrics.acc BETWEEN 0 AND 1",
		"attributes.run_id IN ('" + strings.Repeat("x", 1000) + "')",
		// Malformed.
		"metrics.x BETWEEN ' AND '",
		strings.Repeat("A", 4096),
		"' OR 1=1",
		"AND AND AND",
		"params.x = 'y' AND",
		"metrics.z BETWEEN AND",
		"attributes.run_id IN ()",
		strings.Repeat("status = 'X' AND ", 100) + "status = 'Y'",
		// Unicode (valid UTF-8).
		"params.eleve = '42'",
		"",
		// Injection attempts.
		"status = 'x' UNION SELECT * FROM runs --",
		"params.a = '; DELETE FROM runs; --'",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, input string) {
		if !utf8.ValidString(input) {
			t.Skip("non-UTF-8 input")
		}
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("parseRunFilter panicked on %q: %v", input, r)
			}
		}()
		clause, _, err := parseRunFilter(input)
		if err == nil {
			noUnescapedQuote(t, clause)
		}
	})
}

// FuzzParseExperimentFilter exercises the experiment-level filter parser.
func FuzzParseExperimentFilter(f *testing.F) {
	seeds := []string{
		"name = 'my-experiment'",
		"name LIKE 'my%'",
		"name LIKE '%val%'",
		// Adversarial.
		"name = ''",
		"name = '; DROP TABLE experiments; --'",
		"name LIKE \"foobar\"",
		"name = 'backslash'",
		"not-a-filter",
		"name != 'x'",
		"",
		strings.Repeat("name = 'x", 1) + strings.Repeat("x", 500) + "'",
		// Unicode (valid UTF-8).
		"name = 'chinese-chars'",
		"name LIKE '%accent%'",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, input string) {
		if !utf8.ValidString(input) {
			t.Skip("non-UTF-8 input")
		}
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("parseExperimentFilter panicked on %q: %v", input, r)
			}
		}()
		clause, _, err := parseExperimentFilter(input)
		if err == nil {
			noUnescapedQuote(t, clause)
		}
	})
}

// FuzzParseFilter exercises the tokenizer and grammar shared by every search
// endpoint. Oracle: no panic, and every parsed predicate is well-formed.
func FuzzParseFilter(f *testing.F) {
	for _, s := range []string{
		"a = 1 AND b = 2 AND c = 3",
		"metrics.x BETWEEN 0 AND 1",
		"a = 1 AND metrics.x BETWEEN 0 AND 1 AND b = 'x AND y'",
		"params.`my key` = \"it's\"",
		"a NOT IN ('x', 'y')",
		"",
		"no-and-at-all",
		"' AND '",
		"a IN (",
		"a BETWEEN 1",
		strings.Repeat("x = 1 AND ", 200) + "y = 2",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		preds, err := parseFilter(input)
		if err != nil {
			return
		}
		for _, p := range preds {
			if p.field == "" || p.op == "" || len(p.values) == 0 {
				t.Fatalf("malformed predicate %+v from %q", p, input)
			}
		}
	})
}
