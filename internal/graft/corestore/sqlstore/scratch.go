package sqlstore

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/feder-cr/git-ai/internal/graft/corestore"
)

// ListScratches implements corestore.MetaStore.
func (s *Store) ListScratches(ctx context.Context, storage string) ([]corestore.Repository, error) {
	query := "SELECT " + repoColumns + " FROM graft_repositories WHERE kind = 'scratch' AND archived_at IS NULL"
	var args []any
	if storage != "" {
		query += " AND storage = ?"
		args = append(args, storage)
	}
	query += " ORDER BY repo_id"

	var repos []corestore.Repository
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		repos = nil

		rows, err := tx.QueryContext(ctx, s.bind(query), args...)
		if err != nil {
			return fmt.Errorf("list scratch repositories: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			r, err := scanRepoState(rows.Scan)
			if err != nil {
				return fmt.Errorf("scan scratch repository: %w", err)
			}
			repos = append(repos, toRepository(r))
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return repos, nil
}

// ExpiredScratches implements corestore.MetaStore.
func (s *Store) ExpiredScratches(ctx context.Context, storage string, at time.Time) ([]corestore.RepoKey, error) {
	query := "SELECT storage, relative_path FROM graft_repositories WHERE kind = 'scratch' AND archived_at IS NULL AND expires_at IS NOT NULL AND expires_at <= ?"
	args := []any{s.timeArg(at)}
	if storage != "" {
		query += " AND storage = ?"
		args = append(args, storage)
	}
	query += " ORDER BY repo_id"

	var keys []corestore.RepoKey
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		keys = nil

		rows, err := tx.QueryContext(ctx, s.bind(query), args...)
		if err != nil {
			return fmt.Errorf("list expired scratch repositories: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var storage, relativePath string
			if err := rows.Scan(&storage, &relativePath); err != nil {
				return fmt.Errorf("scan expired scratch repository: %w", err)
			}
			keys = append(keys, corestore.RepoKey{Storage: storage, RelativePath: relativePath})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return keys, nil
}

// PromoteScratch implements corestore.MetaStore.
func (s *Store) PromoteScratch(ctx context.Context, key corestore.RepoKey) (corestore.Repository, error) {
	if !storableKey(key) {
		return corestore.Repository{}, corestore.ErrRepositoryNotFound
	}

	var repo corestore.Repository
	err := s.withTx(ctx, nil, func(tx *sql.Tx) error {
		r, err := s.selectRepository(ctx, tx, "storage = ? AND relative_path = ?", []any{key.Storage, key.RelativePath}, true)
		if err != nil {
			return err
		}
		if r.kind != "scratch" {
			return corestore.ErrRepositoryNotScratch
		}

		if _, err := tx.ExecContext(ctx, s.bind("UPDATE graft_repositories SET kind = 'formal', expires_at = NULL, scratch_owner = NULL WHERE repo_id = ?"), r.id); err != nil {
			return fmt.Errorf("promote scratch repository: %w", err)
		}

		r.kind = "formal"
		r.expiresAt = time.Time{}
		r.scratchOwner = ""
		repo = toRepository(r)
		return nil
	})
	if err != nil {
		return corestore.Repository{}, err
	}
	return repo, nil
}
