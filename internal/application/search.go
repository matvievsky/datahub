package application

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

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

type SimilarityQuery = struct {
	VersionID      string        `json:"version_id"`
	Split          string        `json:"split"`
	EmbeddingModel string        `json:"embedding_model"`
	QueryVector    domain.Vector `json:"query_vector"`
	TopK           int           `json:"top_k"`
}

func (s *Service) SearchSimilar(ctx context.Context, req SimilarityQuery) ([]searchItem, error) {
	if strings.TrimSpace(req.VersionID) == "" {
		return nil, domain.ValidationError("version_id is required")
	}
	if err := domain.ValidateEmbedding(domain.EmbeddingInput{
		ExternalKey:    "search-query",
		EmbeddingModel: req.EmbeddingModel,
		Vector:         req.QueryVector,
	}); err != nil {
		return nil, err
	}
	if err := ValidateSplit(req.Split); err != nil {
		return nil, err
	}
	topK := req.TopK
	if topK == 0 {
		topK = 10
	}
	if topK < 1 || topK > 1000 {
		return nil, &domain.AppError{Code: domain.CodeBadRequest, Message: "top_k must be between 1 and 1000"}
	}

	ref, err := s.ResolveVersion(ctx, req.VersionID)
	if err != nil {
		return nil, err
	}

	query := `SELECT r.external_key, r.id, r.split, r.payload, 1 - (e.embedding <=> $1::vector) AS score
		FROM embeddings e JOIN readable_records r ON r.id = e.record_id
		WHERE e.embedding_model = $2 AND r.version_id = $3
		  AND ` + UsableEmbeddingSQL + `
		  AND (e.embedding <=> $1::vector) <> 'NaN'::double precision`
	args := []any{FormatVector(req.QueryVector), req.EmbeddingModel, ref.ID}
	n := 3
	if req.Split != "" {
		n++
		query += fmt.Sprintf(" AND r.split = $%d", n)
		args = append(args, req.Split)
	}
	n++
	query += fmt.Sprintf(" ORDER BY e.embedding <=> $1::vector LIMIT $%d", n)
	args = append(args, topK)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (searchItem, error) {
		var item searchItem
		var payload []byte
		err := row.Scan(&item.ExternalKey, &item.RecordID, &item.Split, &payload, &item.Score)
		item.Payload = payload
		return item, err
	})
}
