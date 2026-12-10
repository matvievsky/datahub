package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

// searchItem — a vector search result.
type searchItem struct {
	ExternalKey string          `json:"external_key"`
	RecordID    int64           `json:"record_id"`
	Split       string          `json:"split"`
	Payload     json.RawMessage `json:"payload"`
	Score       float64         `json:"score"`
}

// handleSearchSimilar — POST /search/similar: find similar records by vector
// with version/split/model filters (filters applied before result formation;
// score — cosine similarity, descending).
func (s *Server) handleSearchSimilar(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VersionID      string        `json:"version_id"`
		Split          string        `json:"split"`
		EmbeddingModel string        `json:"embedding_model"`
		QueryVector    domain.Vector `json:"query_vector"`
		TopK           int           `json:"top_k"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.VersionID) == "" {
		writeUnprocessable(w, "version_id is required")
		return
	}
	if err := domain.ValidateEmbedding(domain.EmbeddingInput{
		ExternalKey:    "search-query",
		EmbeddingModel: req.EmbeddingModel,
		Vector:         req.QueryVector,
	}); err != nil {
		s.writeErr(w, err) // 422: vector dimension/finite/non-zero
		return
	}
	if req.Split != "" && !domain.ValidSplits[req.Split] {
		writeUnprocessable(w, "split must be one of train/val/test")
		return
	}
	topK := req.TopK
	if topK == 0 {
		topK = 10
	}
	if topK < 1 || topK > 1000 {
		writeBadRequest(w, "top_k must be between 1 and 1000")
		return
	}

	ref, err := s.resolveVersion(r.Context(), req.VersionID)
	if err != nil {
		s.writeErr(w, err)
		return
	}

	query := `SELECT r.external_key, r.id, r.split, r.payload, 1 - (e.embedding <=> $1::vector) AS score
		FROM embeddings e JOIN readable_records r ON r.id = e.record_id
		WHERE e.embedding_model = $2 AND r.version_id = $3
		  AND ` + application.UsableEmbeddingSQL + `
		  AND (e.embedding <=> $1::vector) <> 'NaN'::double precision`
	args := []any{application.FormatVector(req.QueryVector), req.EmbeddingModel, ref.ID}
	n := 3
	if req.Split != "" {
		n++
		query += fmt.Sprintf(" AND r.split = $%d", n)
		args = append(args, req.Split)
	}
	n++
	query += fmt.Sprintf(" ORDER BY e.embedding <=> $1::vector LIMIT $%d", n)
	args = append(args, topK)

	rows, err := s.pool.Query(r.Context(), query, args...)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer rows.Close()
	items := make([]searchItem, 0)
	for rows.Next() {
		var it searchItem
		var payload []byte
		if err := rows.Scan(&it.ExternalKey, &it.RecordID, &it.Split, &payload, &it.Score); err != nil {
			s.writeErr(w, err)
			return
		}
		it.Payload = json.RawMessage(payload)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
