package knowledge

import (
	"context"
	"database/sql"
	"log"

	"github.com/jullury/akama/internal/storage"
)

// FindSimilar searches for similar completed jobs using vector similarity.
// Vector similarity requires pgvector (PostgreSQL). Without a PostgreSQL
// backend this is disabled; it returns no similar jobs.
func FindSimilar(ctx context.Context, db *sql.DB, ollamaURL string, text string, limit int) ([]storage.Job, error) {
	return FindSimilarForRepo(ctx, db, ollamaURL, text, "", limit)
}

// FindSimilarForRepo searches for similar completed jobs, optionally filtering
// by repository. Vector similarity requires pgvector (PostgreSQL). Without a
// PostgreSQL backend this is disabled; it returns no similar jobs.
func FindSimilarForRepo(ctx context.Context, db *sql.DB, ollamaURL string, text string, repoURL string, limit int) ([]storage.Job, error) {
	log.Printf("[knowledge] vector similarity search disabled without PostgreSQL backend")
	return nil, nil
}
