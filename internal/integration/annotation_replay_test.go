package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	httpadapter "github.com/matvievsky/datahub/internal/adapter/http"
	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/config"
	"github.com/matvievsky/datahub/internal/domain"
)

func TestAnnotationReplay(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := context.Background()
	dataset := newDataset(t, "annotation-replay")
	version := newVersion(t, dataset, "v1", 1)
	records := []domain.RecordInput{
		makeRecord(t, "v1", "a", "g", "train", "first"),
		makeRecord(t, "v1", "b", "g", "train", "second"),
	}
	if _, err := bulkUpsert(t, pool, dataset, version, records); err != nil {
		t.Fatal(err)
	}
	var recordIDs []int64
	if err := pool.QueryRow(ctx, "SELECT array_agg(id ORDER BY external_key) FROM records WHERE version_id=$1", version).Scan(&recordIDs); err != nil {
		t.Fatal(err)
	}
	router := httpadapter.NewServer(pool, config.Config{}, slog.Default()).Router()
	post := func(id int64, a domain.AnnotationInput) int {
		body, err := json.Marshal(a)
		if err != nil {
			t.Error(err)
			return 0
		}
		rec := httptest.NewRecorder()
		path := fmt.Sprintf("/records/%d/annotations", id)
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)))
		if rec.Code == http.StatusOK || rec.Code == http.StatusCreated {
			var result struct {
				Status        string `json:"status"`
				RecordID      int64  `json:"record_id"`
				AnnotationKey string `json:"annotation_key"`
			}
			want := "created"
			if rec.Code == http.StatusOK {
				want = "skipped"
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil ||
				result.Status != want || result.RecordID != id || result.AnnotationKey != a.AnnotationKey {
				t.Errorf("unexpected annotation response %d: %s", rec.Code, rec.Body)
			}
		}
		return rec.Code
	}

	annotation := domain.AnnotationInput{
		AnnotationKey: "a1", AnnotationType: "label", Annotator: "annotator_a",
		Confidence: "0.9", Value: json.RawMessage(`{"label":"x","score":1}`),
	}
	if code := post(recordIDs[0], annotation); code != http.StatusCreated {
		t.Fatalf("new annotation: HTTP %d", code)
	}
	equivalent := annotation
	equivalent.Value = json.RawMessage(`{"score":1.0,"label":"x"}`)
	equivalent.Confidence = "0.90"
	if code := post(recordIDs[0], equivalent); code != http.StatusOK {
		t.Fatalf("equivalent annotation: HTTP %d", code)
	}
	if code := post(recordIDs[1], annotation); code != http.StatusConflict {
		t.Errorf("same key on another record: HTTP %d", code)
	}
	for name, change := range map[string]func(*domain.AnnotationInput){
		"type":       func(a *domain.AnnotationInput) { a.AnnotationType = "quality" },
		"annotator":  func(a *domain.AnnotationInput) { a.Annotator = "annotator_b" },
		"confidence": func(a *domain.AnnotationInput) { a.Confidence = "0.5" },
		"value":      func(a *domain.AnnotationInput) { a.Value = json.RawMessage(`null`) },
	} {
		changed := annotation
		change(&changed)
		if code := post(recordIDs[0], changed); code != http.StatusConflict {
			t.Errorf("changed %s: HTTP %d", name, code)
		}
	}

	for _, same := range []bool{true, false} {
		first := annotation
		first.AnnotationKey = fmt.Sprintf("parallel-%t", same)
		second := first
		want := []int{http.StatusOK, http.StatusCreated}
		if !same {
			second.Annotator = "annotator_b"
			want = []int{http.StatusCreated, http.StatusConflict}
		}
		start := make(chan struct{})
		out := make(chan int, 2)
		for _, candidate := range []domain.AnnotationInput{first, second} {
			go func() {
				<-start
				out <- post(recordIDs[0], candidate)
			}()
		}
		close(start)
		got := []int{<-out, <-out}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("concurrent annotation requests (identical=%t): HTTP %v, want %v", same, got, want)
		}
	}

	if _, err := application.PublishVersion(ctx, pool, version); err != nil {
		t.Fatal(err)
	}
	if code := post(recordIDs[0], annotation); code != http.StatusConflict {
		t.Errorf("annotation on published version: HTTP %d", code)
	}
	// The importer can still replay an existing annotation after publication.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	confidence := equivalent.Confidence.String()
	counts, err := application.AnnotationBulkInsert(ctx, tx, []application.AnnotationRow{{
		RecordID: recordIDs[0], AnnotationKey: equivalent.AnnotationKey, AnnotationType: equivalent.AnnotationType,
		Annotator: equivalent.Annotator, Value: equivalent.Value, Confidence: &confidence,
	}})
	if err != nil || counts.Inserted != 0 || counts.Skipped != 1 {
		t.Fatalf("import replay after publication: %+v, %v", counts, err)
	}
}
