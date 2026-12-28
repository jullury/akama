package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"math"
	"sort"

	"github.com/jullury/akama/internal/storage"
)

// FindSimilar searches for similar completed jobs using cosine similarity
// over Ollama embeddings stored in SQLite. No PostgreSQL/pgvector required.
func FindSimilar(ctx context.Context, db *sql.DB, ollamaURL string, text string, limit int) ([]storage.Job, error) {
	return FindSimilarForRepo(ctx, db, ollamaURL, text, "", limit)
}

// FindSimilarForRepo searches for similar completed jobs, optionally filtering
// by repository. Uses cosine similarity over Ollama embeddings stored in the
// job_embeddings SQLite table. Falls back to an empty result when Ollama is
// unavailable or no embeddings exist.
func FindSimilarForRepo(ctx context.Context, db *sql.DB, ollamaURL string, text string, repoURL string, limit int) ([]storage.Job, error) {
	if ollamaURL == "" {
		log.Printf("[knowledge] Ollama URL not configured; similarity search disabled")
		return nil, nil
	}

	queryEmb, err := getEmbedding(ctx, ollamaURL, text)
	if err != nil {
		log.Printf("[knowledge] query embedding: %v", err)
		return nil, nil
	}
	if queryEmb == nil {
		return nil, nil
	}

	// Load all stored embeddings.
	type embEntry struct {
		jobID     int64
		embedding []float32
	}
	rows, err := db.QueryContext(ctx, `SELECT job_id, embedding FROM job_embeddings`)
	if err != nil {
		log.Printf("[knowledge] load embeddings: %v", err)
		return nil, nil
	}
	defer rows.Close()

	var entries []embEntry
	for rows.Next() {
		var jobID int64
		var embJSON string
		if err := rows.Scan(&jobID, &embJSON); err != nil {
			continue
		}
		var emb []float32
		if err := json.Unmarshal([]byte(embJSON), &emb); err != nil || len(emb) == 0 {
			continue
		}
		entries = append(entries, embEntry{jobID: jobID, embedding: emb})
	}

	if len(entries) == 0 {
		return nil, nil
	}

	// Compute cosine similarity for each entry.
	type scored struct {
		jobID   int64
		score   float64
		embedding []float32
	}
	scoredList := make([]scored, 0, len(entries))
	for _, e := range entries {
		s := cosineSimilarity(queryEmb, e.embedding)
		scoredList = append(scoredList, scored{jobID: e.jobID, score: s, embedding: e.embedding})
	}

	// Sort by similarity descending.
	sort.Slice(scoredList, func(i, j int) bool {
		return scoredList[i].score > scoredList[j].score
	})

	// Collect top candidates, optionally filtering by repo.
	var similar []storage.Job
	seen := make(map[int64]bool)
	for _, s := range scoredList {
		if len(similar) >= limit {
			break
		}
		if seen[s.jobID] {
			continue
		}
		seen[s.jobID] = true

		j, err := storage.GetJob(db, s.jobID)
		if err != nil || j == nil {
			continue
		}
		if repoURL != "" && j.RepoURL != repoURL {
			continue
		}
		similar = append(similar, *j)
	}

	log.Printf("[knowledge] found %d similar jobs (limit=%d, repo=%s)", len(similar), limit, repoURL)
	return similar, nil
}

// cosineSimilarity computes the cosine similarity between two vectors.
func cosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(b) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
