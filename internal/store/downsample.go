// Package store — LTTB (Largest-Triangle-Three-Buckets) downsampler.
//
// Implements Steinarsson's algorithm: split N points into `target` buckets,
// pick one representative point per bucket using the largest triangle area
// formed with the previous selected point and the average of the next bucket.
//
// Reference: Steinarsson, S. (2013). "Downsampling Time Series for Visual
// Representation." MSc thesis, University of Iceland.
// https://skemman.is/handle/1946/15343
package store

import (
	"math"

	"github.com/gorevds/litemlflow/internal/model"
)

// DownsampleLTTB reduces points to at most target representatives using the
// Largest-Triangle-Three-Buckets algorithm.
//
// Edge cases:
//   - target < 3: return all points unchanged (not enough to form any triangle).
//   - len(points) <= target: return all points unchanged.
//   - The first and last points are always included.
func DownsampleLTTB(points []model.Metric, target int) []model.Metric {
	n := len(points)
	if target < 3 || n <= target {
		return points
	}

	// Steps are the x axis when every point shares one timestamp (e.g. a series
	// backfilled in a single batch); otherwise all triangles have zero area.
	x := func(m model.Metric) float64 { return float64(m.Timestamp) }
	if points[0].Timestamp == points[n-1].Timestamp {
		x = func(m model.Metric) float64 { return float64(m.Step) }
	}

	out := make([]model.Metric, 0, target)
	out = append(out, points[0])
	prev := points[0]

	// The interior points 1..n-2 are split into target-2 half-open buckets.
	// n > target makes every bucket at least one point wide.
	width := float64(n-2) / float64(target-2)
	bound := func(i int) int { return int(math.Floor(float64(i)*width)) + 1 }
	for i := 0; i < target-2; i++ {
		start, end := bound(i), bound(i+1)
		// Average of the next bucket; past the last one that is the end point.
		nextEnd := min(bound(i+2), n)
		var avgX, avgY float64
		for _, p := range points[end:nextEnd] {
			avgX += x(p)
			avgY += p.Value
		}
		avgX /= float64(nextEnd - end)
		avgY /= float64(nextEnd - end)

		// Keep the point forming the largest triangle with the previously
		// kept point and that average.
		aX, aY := x(prev), prev.Value
		maxArea := -1.0
		best := start
		for j := start; j < end; j++ {
			area := math.Abs((x(points[j])-aX)*(avgY-aY) - (avgX-aX)*(points[j].Value-aY))
			if area > maxArea {
				maxArea = area
				best = j
			}
		}
		prev = points[best]
		out = append(out, prev)
	}
	return append(out, points[n-1])
}
