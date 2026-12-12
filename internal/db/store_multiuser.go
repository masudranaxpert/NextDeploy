package db

import (
	"context"
	"database/sql"
	"time"
)

func (s *Store) AddCollaborator(ctx context.Context, appID string, userID int64, role string, permissions ...string) error {
	perms := "[]"
	if len(permissions) > 0 && permissions[0] != "" {
		perms = permissions[0]
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO app_collaborators (app_id, user_id, role, permissions, created_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(app_id, user_id) DO UPDATE SET role = excluded.role, permissions = excluded.permissions`,
		appID, userID, role, perms, time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) RemoveCollaborator(ctx context.Context, appID string, userID int64) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM app_collaborators WHERE app_id = ? AND user_id = ?`,
		appID, userID)
	return err
}

func (s *Store) GetCollaborator(ctx context.Context, appID string, userID int64) (AppCollaborator, error) {
	var c AppCollaborator
	var created string
	err := s.reader().QueryRowContext(ctx,
		`SELECT app_id, user_id, role, COALESCE(permissions, '[]'), created_at FROM app_collaborators WHERE app_id = ? AND user_id = ?`,
		appID, userID).Scan(&c.AppID, &c.UserID, &c.Role, &c.Permissions, &created)
	if err != nil {
		return AppCollaborator{}, err
	}
	c.CreatedAt, _ = time.Parse(time.RFC3339, created)
	return c, nil
}

type CollaboratorDetail struct {
	UserID      int64
	Username    string
	Role        string
	Permissions string
	CreatedAt   time.Time
}

func (s *Store) ListCollaboratorsWithUsers(ctx context.Context, appID string) ([]CollaboratorDetail, error) {
	rows, err := s.reader().QueryContext(ctx,
		`SELECT c.user_id, u.username, c.role, COALESCE(c.permissions, '[]'), c.created_at
		 FROM app_collaborators c
		 JOIN users u ON u.id = c.user_id
		 WHERE c.app_id = ?
		 ORDER BY c.created_at ASC`,
		appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CollaboratorDetail
	for rows.Next() {
		var d CollaboratorDetail
		var created string
		if err := rows.Scan(&d.UserID, &d.Username, &d.Role, &d.Permissions, &created); err != nil {
			return nil, err
		}
		d.CreatedAt, _ = time.Parse(time.RFC3339, created)
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) ListCollaborators(ctx context.Context, appID string) ([]AppCollaborator, error) {
	rows, err := s.reader().QueryContext(ctx,
		`SELECT app_id, user_id, role, COALESCE(permissions, '[]'), created_at FROM app_collaborators WHERE app_id = ?`,
		appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppCollaborator
	for rows.Next() {
		var c AppCollaborator
		var created string
		if err := rows.Scan(&c.AppID, &c.UserID, &c.Role, &c.Permissions, &created); err != nil {
			return nil, err
		}
		c.CreatedAt, _ = time.Parse(time.RFC3339, created)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) AddPrivateRegistry(ctx context.Context, reg PrivateRegistry) (int64, error) {
	var uid interface{}
	if reg.UserID != nil {
		uid = *reg.UserID
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO private_registries (user_id, name, server_address, username, password_encrypted, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		uid, reg.Name, reg.ServerAddress, reg.Username, reg.PasswordEncrypted, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) UpdatePrivateRegistry(ctx context.Context, reg PrivateRegistry) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE private_registries SET name = ?, server_address = ?, username = ?, password_encrypted = ? WHERE id = ?`,
		reg.Name, reg.ServerAddress, reg.Username, reg.PasswordEncrypted, reg.ID)
	return err
}

func (s *Store) DeletePrivateRegistry(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM private_registries WHERE id = ?`, id)
	return err
}

func (s *Store) GetPrivateRegistry(ctx context.Context, id int64) (PrivateRegistry, error) {
	var r PrivateRegistry
	var created string
	var uid sql.NullInt64
	err := s.reader().QueryRowContext(ctx,
		`SELECT id, user_id, name, server_address, username, password_encrypted, created_at FROM private_registries WHERE id = ?`,
		id).Scan(&r.ID, &uid, &r.Name, &r.ServerAddress, &r.Username, &r.PasswordEncrypted, &created)
	if err != nil {
		return PrivateRegistry{}, err
	}
	if uid.Valid {
		val := uid.Int64
		r.UserID = &val
	}
	r.CreatedAt, _ = time.Parse(time.RFC3339, created)
	return r, nil
}

func (s *Store) ListPrivateRegistries(ctx context.Context, userID *int64) ([]PrivateRegistry, error) {
	var query string
	var args []interface{}
	if userID != nil {
		query = `SELECT id, user_id, name, server_address, username, password_encrypted, created_at 
		         FROM private_registries WHERE user_id = ? ORDER BY id ASC`
		args = append(args, *userID)
	} else {
		query = `SELECT id, user_id, name, server_address, username, password_encrypted, created_at 
		         FROM private_registries ORDER BY id ASC`
	}
	rows, err := s.reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PrivateRegistry
	for rows.Next() {
		var r PrivateRegistry
		var created string
		var uid sql.NullInt64
		if err := rows.Scan(&r.ID, &uid, &r.Name, &r.ServerAddress, &r.Username, &r.PasswordEncrypted, &created); err != nil {
			return nil, err
		}
		if uid.Valid {
			val := uid.Int64
			r.UserID = &val
		}
		r.CreatedAt, _ = time.Parse(time.RFC3339, created)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetLimitedUserResourceSummary(ctx context.Context) (count int, memoryMB int64, cpus float64, err error) {
	err = s.reader().QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(max_memory_mb), 0), COALESCE(SUM(max_cpus), 0)
		 FROM users WHERE role != 'admin' AND status = 'active'`).
		Scan(&count, &memoryMB, &cpus)
	return
}

func (s *Store) CountAppsOwnedByUser(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM apps WHERE owner_id = ?`, userID).Scan(&n)
	return n, err
}

func (s *Store) GetGlobalAllocatedResources(ctx context.Context) (totalMemoryMB int64, totalCPUs float64, err error) {
	err = s.reader().QueryRowContext(ctx,
		`SELECT COALESCE(SUM(max_memory_mb), 0), COALESCE(SUM(max_cpus), 0) FROM users WHERE status = 'active'`).Scan(&totalMemoryMB, &totalCPUs)
	return
}

func (s *Store) TransferAppOwnership(ctx context.Context, appID string, newOwnerID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE apps SET owner_id = ? WHERE id = ?`, newOwnerID, appID)
	return err
}

// ClaimOrphanedRegistries gives registries created before ownership was strict (no owner,
// i.e. "global") to the first admin, so they stop being visible to every user.
func (s *Store) ClaimOrphanedRegistries(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE private_registries
		SET user_id = (SELECT id FROM users WHERE role = 'admin' ORDER BY id LIMIT 1)
		WHERE user_id IS NULL AND EXISTS (SELECT 1 FROM users WHERE role = 'admin')`)
	return err
}
