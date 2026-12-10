package domain

import (
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// parityFixture — line from testdata/hash_parity.jsonl: the Go hash must
// match the Python reference byte-for-byte (tests/helpers.py, content_hash).
type parityFixture struct {
	GroupKey    string `json:"group_key"`
	Split       string `json:"split"`
	PayloadJSON string `json:"payload_json"` // string with the JSON payload
	Hash        string `json:"hash"`
	Canonical   string `json:"canonical"`
}

func loadParityFixtures(t *testing.T) []parityFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "hash_parity.jsonl"))
	if err != nil {
		t.Fatalf("read hash_parity fixtures: %v", err)
	}
	var out []parityFixture
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var f parityFixture
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("fixture %d: %v", i+1, err)
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		t.Fatal("no parity fixtures found")
	}
	return out
}

// TestContentHashFixtures compares the Go hash and canonical string with
// the Python reference on fixtures (incl. non-ASCII, nested payload,
// escape sequences, float forms, bigint and empty payload).
func TestContentHashFixtures(t *testing.T) {
	for i, f := range loadParityFixtures(t) {
		got, err := ContentHash(f.GroupKey, f.Split, json.RawMessage(f.PayloadJSON))
		if err != nil {
			t.Errorf("fixture %d (%s/%s): %v", i+1, f.GroupKey, f.Split, err)
			continue
		}
		if got != f.Hash {
			t.Errorf("fixture %d (%s/%s): go hash %s != python %s", i+1, f.GroupKey, f.Split, got, f.Hash)
		}
		payload, err := ParseJSON(json.RawMessage(f.PayloadJSON))
		if err != nil {
			t.Errorf("fixture %d: parse payload: %v", i+1, err)
			continue
		}
		canon, err := CanonicalJSON(map[string]any{"group_key": f.GroupKey, "split": f.Split, "payload": payload})
		if err != nil {
			t.Errorf("fixture %d: canonical: %v", i+1, err)
			continue
		}
		if string(canon) != f.Canonical {
			t.Errorf("fixture %d canonical mismatch:\n go: %s\n py: %s", i+1, canon, f.Canonical)
		}
	}
}

// TestContentHashPythonParity — live check against the Python reference:
// content_hash from tests/helpers.py computes hashes for the same cases
// (fixtures + extra: non-ASCII, nesting, float forms, bigint,
// control chars, unicode keys). The Go hash must match byte-for-byte.
func TestContentHashPythonParity(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available, skipping live parity check")
	}
	_, thisFile, _, _ := runtime.Caller(0)
	helpersDir, err := filepath.Abs(filepath.Join(filepath.Dir(thisFile), "..", "..", "tests"))
	if err != nil {
		t.Fatalf("helpers dir: %v", err)
	}

	type cs struct{ group, split, payload string }
	var cases []cs
	for _, f := range loadParityFixtures(t) {
		cases = append(cases, cs{f.GroupKey, f.Split, f.PayloadJSON})
	}
	extras := []string{
		`{"text":"Привет 🌍","n":100}`,
		`{"text":"nested","a":{"z":1,"y":[true,false,null,1.5,-0.0]}}`,
		`{"text":"floats","v":[100.0,1e16,0.1,1e-5,-2.5,1234567890123456.0,0.0001,1e21,2.0]}`,
		`{"text":"bigint","n":123456789012345678901234567890}`,
		`{}`,
		`{"ключ":"значение","text":"t"}`,
		`{"text":"list","a":[1,2,3],"b":{"c":[],"d":{}}}`,
	}
	for _, p := range extras {
		cases = append(cases, cs{"g-parity", "train", p})
	}

	dir := t.TempDir()
	casesPath := filepath.Join(dir, "cases.jsonl")
	var b strings.Builder
	for _, c := range cases {
		gk, _ := json.Marshal(c.group)
		sp, _ := json.Marshal(c.split)
		// payload — valid JSON text; encoded as a string so the case line
		// stays valid JSON even with control characters inside
		pj, err := json.Marshal(c.payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		b.WriteString(`{"group_key":` + string(gk) + `,"split":` + string(sp) + `,"payload_json":` + string(pj) + "}\n")
	}
	if err := os.WriteFile(casesPath, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write cases: %v", err)
	}
	script := `import importlib, json, sys, types
sys.path.insert(0, sys.argv[1])
try:
    importlib.import_module("helpers")
except ImportError:
    # helpers.py may pull in requests — substitute a stub for the hash check
    sys.modules["requests"] = types.ModuleType("requests")
    importlib.import_module("helpers")
from helpers import content_hash
for line in open(sys.argv[2], encoding="utf-8"):
    line = line.strip()
    if not line:
        continue
    o = json.loads(line)
    payload = json.loads(o["payload_json"], strict=False)
    print(content_hash(o["group_key"], o["split"], payload))
`
	scriptPath := filepath.Join(dir, "parity.py")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}
	out, err := exec.Command(py, scriptPath, helpersDir, casesPath).CombinedOutput()
	if err != nil {
		t.Fatalf("python parity run failed: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != len(cases) {
		t.Fatalf("python produced %d lines, expected %d", len(lines), len(cases))
	}
	for i, c := range cases {
		got, err := ContentHash(c.group, c.split, json.RawMessage(c.payload))
		if err != nil {
			t.Errorf("case %d (%s): %v", i, c.payload, err)
			continue
		}
		if got != lines[i] {
			t.Errorf("case %d payload=%s:\n go: %s\n py: %s", i, c.payload, got, lines[i])
		}
	}
}

// TestFormatPythonFloat — float64 formatting like Python repr().
func TestFormatPythonFloat(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{100.0, "100.0"},
		{1e16, "1e+16"},
		{0.1, "0.1"},
		{1e-5, "1e-05"},
		{math.Copysign(0, -1), "-0.0"},
		{1e21, "1e+21"},
		{2.5, "2.5"},
		{1234567890123456.0, "1234567890123456.0"},
		{0.0001, "0.0001"},
		{-2.5, "-2.5"},
		{1e15, "1000000000000000.0"},
		{1e-4, "0.0001"},
	}
	for _, c := range cases {
		got, err := formatPythonFloat(c.in)
		if err != nil {
			t.Errorf("formatPythonFloat(%v): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("formatPythonFloat(%v) = %q, want %q", c.in, got, c.want)
		}
	}
	if _, err := formatPythonFloat(math.NaN()); err == nil {
		t.Error("NaN must be rejected (allow_nan=False)")
	}
	if _, err := formatPythonFloat(math.Inf(1)); err == nil {
		t.Error("Inf must be rejected (allow_nan=False)")
	}
}

type invalidWrapper struct {
	Data   json.RawMessage `json:"data"`
	Kind   string          `json:"kind"`
	Target string          `json:"target"`
}

// TestValidateInvalidExamples — all 9 examples from
// testdata/invalid_examples.jsonl (copy of data/invalid_examples.jsonl)
// must be rejected by validation (§5 of the spec) with code 422.
func TestValidateInvalidExamples(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "invalid_examples.jsonl"))
	if err != nil {
		t.Fatalf("read invalid examples: %v", err)
	}
	// Canonical group→split mapping from the seed dataset: INC-0000000 → train
	// (in v1 and v2). Needed so the validator detects cross_version_split_leak.
	knownGroups := map[string]string{"INC-0000000": "train"}
	rejected, total := 0, 0
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		total++
		var w invalidWrapper
		if err := json.Unmarshal([]byte(line), &w); err != nil {
			t.Errorf("example %d: wrapper parse: %v", i+1, err)
			continue
		}
		var verr error
		switch w.Target {
		case "record":
			var r RecordInput
			if err := json.Unmarshal(w.Data, &r); err != nil {
				t.Errorf("example %d (%s): record parse: %v", i+1, w.Kind, err)
				continue
			}
			verr = ValidateRecord(r, knownGroups)
		case "annotation":
			var a AnnotationInput
			if err := json.Unmarshal(w.Data, &a); err != nil {
				t.Errorf("example %d (%s): annotation parse: %v", i+1, w.Kind, err)
				continue
			}
			verr = ValidateAnnotation(a)
		case "embedding":
			var e EmbeddingInput
			if err := json.Unmarshal(w.Data, &e); err != nil {
				t.Errorf("example %d (%s): embedding parse: %v", i+1, w.Kind, err)
				continue
			}
			verr = ValidateEmbedding(e)
		default:
			t.Errorf("example %d: unknown target %q", i+1, w.Target)
			continue
		}
		if verr == nil {
			t.Errorf("example %d (kind=%s target=%s): NOT rejected", i+1, w.Kind, w.Target)
			continue
		}
		appErr, ok := verr.(*AppError)
		if !ok || appErr.Code != CodeValidation {
			t.Errorf("example %d (kind=%s): expected AppError 422, got %v", i+1, w.Kind, verr)
			continue
		}
		rejected++
	}
	if total != 9 {
		t.Errorf("expected 9 invalid examples, got %d", total)
	}
	if rejected != total {
		t.Errorf("rejected %d/%d", rejected, total)
	}
	t.Logf("invalid examples rejected: %d/%d", rejected, total)
}

// TestValidateRecordValid — a correct record passes validation; a split
// leak via a known group_key is rejected.
func TestValidateRecordValid(t *testing.T) {
	payload := json.RawMessage(`{"text":"hello","n":1}`)
	h, err := ContentHash("g1", "train", payload)
	if err != nil {
		t.Fatalf("content hash: %v", err)
	}
	r := RecordInput{VersionKey: "v1", ExternalKey: "EV-1", GroupKey: "g1", Split: "train", ContentHash: h, Payload: payload}
	if err := ValidateRecord(r, nil); err != nil {
		t.Errorf("valid record rejected: %v", err)
	}
	if err := ValidateRecord(r, map[string]string{"g1": "train"}); err != nil {
		t.Errorf("valid record rejected with matching known groups: %v", err)
	}
	if err := ValidateRecord(r, map[string]string{"g1": "test"}); err == nil {
		t.Error("group split leak must be rejected")
	}
}

// TestValidateBoundaries — boundary rules of §5 of the spec.
func TestValidateBoundaries(t *testing.T) {
	payload := json.RawMessage(`{"text":"x"}`)
	h, err := ContentHash("g1", "train", payload)
	if err != nil {
		t.Fatalf("content hash: %v", err)
	}
	base := RecordInput{ExternalKey: "EV-1", GroupKey: "g1", Split: "train", ContentHash: h, Payload: payload}

	bad := base
	bad.Split = "evaluation"
	if err := ValidateRecord(bad, nil); err == nil {
		t.Error("split 'evaluation' must be rejected")
	}
	bad = base
	bad.ContentHash = strings.Repeat("0", 64)
	if err := ValidateRecord(bad, nil); err == nil {
		t.Error("hash mismatch must be rejected")
	}
	bad = base
	bad.Payload = json.RawMessage(`[1,2]`)
	if err := ValidateRecord(bad, nil); err == nil {
		t.Error("non-object payload must be rejected")
	}
	h2, _ := ContentHash("g1", "train", json.RawMessage(`{"n":1}`))
	if err := ValidateRecord(RecordInput{ExternalKey: "EV-2", GroupKey: "g1", Split: "train", ContentHash: h2, Payload: json.RawMessage(`{"n":1}`)}, nil); err == nil {
		t.Error("payload without text must be rejected")
	}
	h3, _ := ContentHash("g1", "train", json.RawMessage(`{"text":"   "}`))
	if err := ValidateRecord(RecordInput{ExternalKey: "EV-3", GroupKey: "g1", Split: "train", ContentHash: h3, Payload: json.RawMessage(`{"text":"   "}`)}, nil); err == nil {
		t.Error("blank text must be rejected")
	}

	mkAnn := func(conf string) AnnotationInput {
		a := AnnotationInput{AnnotationKey: "k", AnnotationType: "label", ExternalKey: "EV-1", Annotator: "a", Value: json.RawMessage(`{"label":"x"}`)}
		if conf != "" {
			a.Confidence = json.Number(conf)
		}
		return a
	}
	if err := ValidateAnnotation(mkAnn("")); err != nil {
		t.Errorf("missing confidence must pass: %v", err)
	}
	if err := ValidateAnnotation(mkAnn("0")); err != nil {
		t.Errorf("confidence 0 must pass: %v", err)
	}
	if err := ValidateAnnotation(mkAnn("1")); err != nil {
		t.Errorf("confidence 1 must pass: %v", err)
	}
	if err := ValidateAnnotation(mkAnn("1.2")); err == nil {
		t.Error("confidence 1.2 must be rejected")
	}
	if err := ValidateAnnotation(mkAnn("-0.1")); err == nil {
		t.Error("confidence -0.1 must be rejected")
	}

	vec := func(n int, zero bool) []float64 {
		v := make([]float64, n)
		if !zero {
			v[0] = 1
		}
		return v
	}
	if err := ValidateEmbedding(EmbeddingInput{ExternalKey: "EV-1", EmbeddingModel: "m", Vector: vec(383, false)}); err == nil {
		t.Error("383 dimensions must be rejected")
	}
	if err := ValidateEmbedding(EmbeddingInput{ExternalKey: "EV-1", EmbeddingModel: "m", Vector: vec(384, true)}); err == nil {
		t.Error("zero vector must be rejected")
	}
	if err := ValidateEmbedding(EmbeddingInput{ExternalKey: "EV-1", EmbeddingModel: "m", Vector: vec(384, false)}); err != nil {
		t.Errorf("valid embedding rejected: %v", err)
	}
}
