package main

import (
	"math"
	"testing"
)

func TestR329T59ThumbNearIdenticalRejectsLocalStrokeChange(t *testing.T) {
	var a, b [128]uint8
	for i := range a {
		a[i], b[i] = 40, 40
	}
	if !thumbNearIdentical128(&a, &b) {
		t.Fatal("identical thumbs must be near-identical")
	}
	b[5] = 40 + 60 // 单格大差、均差仅约 0.47
	if thumbNearIdentical128(&a, &b) {
		t.Fatal("single-cell stroke change must not be treated as unchanged")
	}
	b[5] = 41
	b[6] = 41
	if !thumbNearIdentical128(&a, &b) {
		t.Fatal("tiny noise must stay near-identical")
	}
}

func TestR329T59ThousandthCeilMatchesFloatCompare(t *testing.T) {
	for _, thr := range []float64{0.048, 0.07, 0.12, 0.29, 0.3, 0.58, 0.6} {
		got := int(math.Ceil(thr*1000.0 - 1e-9))
		want := int(math.Round(thr * 1000.0))
		if got != want {
			t.Fatalf("thr=%v: ceil thousandths=%d want %d", thr, got, want)
		}
	}
}
