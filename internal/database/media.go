package database

import (
	"context"
	"sync"
)

type MediaAsset struct {
	ID          string
	ContentType string
	Data        []byte
}

var (
	mediaMemMu sync.RWMutex
	mediaMem   = map[string]MediaAsset{}
)

func (db *DB) EnsureMediaTable(ctx context.Context) error {
	if !db.IsPostgres() {
		return nil
	}
	_, err := db.Pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS media_uploads (
			id TEXT PRIMARY KEY,
			content_type TEXT NOT NULL,
			data BYTEA NOT NULL,
			byte_size INTEGER NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`)
	return err
}

func (db *DB) SaveMediaAsset(ctx context.Context, asset MediaAsset) error {
	mediaMemMu.Lock()
	if len(mediaMem) >= 128 {
		clear(mediaMem)
	}
	mediaMem[asset.ID] = asset
	mediaMemMu.Unlock()

	if !db.IsPostgres() {
		return nil
	}
	if err := db.EnsureMediaTable(ctx); err != nil {
		return err
	}
	_, err := db.Pool.Exec(ctx, `
		INSERT INTO media_uploads (id, content_type, data, byte_size)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO NOTHING
	`, asset.ID, asset.ContentType, asset.Data, len(asset.Data))
	return err
}

func (db *DB) GetMediaAsset(ctx context.Context, id string) (MediaAsset, bool, error) {
	mediaMemMu.RLock()
	if asset, ok := mediaMem[id]; ok {
		mediaMemMu.RUnlock()
		return asset, true, nil
	}
	mediaMemMu.RUnlock()

	if !db.IsPostgres() {
		return MediaAsset{}, false, nil
	}
	var asset MediaAsset
	err := db.Pool.QueryRow(ctx, `
		SELECT id, content_type, data FROM media_uploads WHERE id = $1
	`, id).Scan(&asset.ID, &asset.ContentType, &asset.Data)
	if err != nil {
		if err.Error() == "no rows in result set" {
			return MediaAsset{}, false, nil
		}
		return MediaAsset{}, false, err
	}
	mediaMemMu.Lock()
	if len(mediaMem) >= 128 {
		clear(mediaMem)
	}
	mediaMem[id] = asset
	mediaMemMu.Unlock()
	return asset, true, nil
}
