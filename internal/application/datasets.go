package application

import (
	"context"
	"strings"
	"time"

	"github.com/matvievsky/datahub/internal/domain"
)

type CreatedDataset struct {
	CreatedAt   time.Time `json:"created_at"`
	DatasetKey  string    `json:"dataset_key"`
	Description string    `json:"description"`
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	TaskType    string    `json:"task_type"`
}

func (s *Service) CreateDataset(ctx context.Context, input domain.DatasetInput) (CreatedDataset, error) {
	if strings.TrimSpace(input.DatasetKey) == "" {
		return CreatedDataset{}, domain.ValidationError("dataset_key is required")
	}
	result := CreatedDataset{
		DatasetKey:  input.DatasetKey,
		Name:        input.Name,
		Description: input.Description,
		TaskType:    input.TaskType,
	}
	err := s.pool.QueryRow(ctx,
		`INSERT INTO datasets (dataset_key, name, description, task_type, status)
		 VALUES ($1, $2, $3, $4, $5)
		 RETURNING id::text, status, created_at`,
		input.DatasetKey, input.Name, input.Description, input.TaskType, input.InitialStatus()).
		Scan(&result.ID, &result.Status, &result.CreatedAt)
	return result, err
}
