package database

import (
	"context"
	"time"
)

func (db *DB) CreateSession(ctx context.Context, digest string, expires time.Time) error {
	if db.IsPostgres() {
		_, err := db.Pool.Exec(ctx, `WITH expired AS (DELETE FROM admin_sessions WHERE expires_at <= now())
			INSERT INTO admin_sessions (token_digest, expires_at) VALUES ($1, $2)`, digest, expires)
		return err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	for key, expiry := range db.sessions {
		if !expiry.After(time.Now()) {
			delete(db.sessions, key)
		}
	}
	db.sessions[digest] = expires
	return nil
}

func (db *DB) ActiveSession(ctx context.Context, digest string) (bool, error) {
	if db.IsPostgres() {
		var active bool
		err := db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM admin_sessions WHERE token_digest=$1 AND expires_at > now())`, digest).Scan(&active)
		return active, err
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.sessions[digest].After(time.Now()), nil
}

func (db *DB) RevokeSession(ctx context.Context, digest string) error {
	if db.IsPostgres() {
		_, err := db.Pool.Exec(ctx, "DELETE FROM admin_sessions WHERE token_digest=$1", digest)
		return err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	delete(db.sessions, digest)
	return nil
}
