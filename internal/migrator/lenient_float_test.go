package migrator

import (
	"encoding/json"
	"math"
	"testing"
)

func TestMetricAcceptsNonFiniteStrings(t *testing.T) {
	var ms []mlflowMetric
	if err := json.Unmarshal([]byte(`[{"key":"a","value":"NaN"},{"key":"b","value":"-Infinity"},{"key":"c","value":1.5}]`), &ms); err != nil {
		t.Fatal(err)
	}
	if !math.IsNaN(float64(ms[0].Value)) || !math.IsInf(float64(ms[1].Value), -1) || ms[2].Value != 1.5 {
		t.Errorf("got %v", ms)
	}
}
