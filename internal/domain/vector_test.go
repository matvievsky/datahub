package domain

import (
	"encoding/json"
	"math"
	"testing"
)

func TestVectorJSONNumbers(t *testing.T) {
	for _, raw := range []string{`[1,null]`, `["1",0]`, `[true,0]`, `[1, 1e100]`} {
		var v Vector
		if err := json.Unmarshal([]byte(raw), &v); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	var v Vector
	if err := json.Unmarshal([]byte(`[0.1,-2,1.4e-45,-0.00E-99999,1e-999999]`), &v); err != nil {
		t.Fatal(err)
	}
	if len(v) != 5 || v[0] != float64(float32(0.1)) || v[1] != -2 || v[2] != math.SmallestNonzeroFloat32 ||
		v[3] != 0 || !math.Signbit(v[3]) || v[4] != 0 {
		t.Errorf("float32 round trip: %v", v)
	}
}

func TestEmbeddingCosineNorm(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []float64
		valid  bool
	}{
		{"nan after nonzero", []float64{1, math.NaN()}, false},
		{"infinity after nonzero", []float64{1, math.Inf(-1)}, false},
		{"float32 overflow", []float64{1, math.MaxFloat64}, false},
		{"rounds to zero", []float64{1e-100}, false},
		{"one coordinate rounds to zero", []float64{1, 1e-100}, true},
		{"float32 subnormal with usable norm", []float64{1, math.SmallestNonzeroFloat32}, true},
		{"squared norm underflows", []float64{math.Ldexp(1, -76)}, false},
		{"squared norm remains nonzero", []float64{math.Ldexp(1, -74)}, true},
		{"squared norm remains finite", []float64{math.Ldexp(1, 63)}, true},
		{"squared norm overflows", []float64{math.Ldexp(1, 64)}, false},
		{"sum of finite squares overflows", []float64{1e19, 1e19, 1e19, 1e19}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := make(Vector, EmbeddingDimension)
			copy(v, tc.values)
			err := ValidateEmbedding(EmbeddingInput{ExternalKey: "r", EmbeddingModel: "m", Vector: v})
			if (err == nil) != tc.valid {
				t.Fatalf("validation error = %v, want valid=%t", err, tc.valid)
			}
		})
	}
}
