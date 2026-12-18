package state

import "context"

// Share is a temporary Drive share on a source file that may still be in
// place. PermID is empty when the run stopped before Drive returned it.
type Share struct {
	FileID, PermID, SrcEmail string
}

// IntendShare records that a temporary share on fileID is about to be made.
func (s *DB) IntendShare(ctx context.Context, fileID, srcEmail string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO shares (file_id, perm_id, src_email, created) VALUES (?, '', ?, ?)
		 ON CONFLICT (file_id) DO UPDATE SET src_email = excluded.src_email`,
		fileID, srcEmail, s.stamp())
	return err
}

// ShareGranted records the permission ID of a share made after IntendShare.
func (s *DB) ShareGranted(ctx context.Context, fileID, permID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE shares SET perm_id = ? WHERE file_id = ?`, permID, fileID)
	return err
}

// ShareRemoved forgets a share once it is gone.
func (s *DB) ShareRemoved(ctx context.Context, fileID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM shares WHERE file_id = ?`, fileID)
	return err
}

// Shares lists the temporary shares that may still be in place.
func (s *DB) Shares(ctx context.Context) ([]Share, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT file_id, perm_id, src_email FROM shares ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Share
	for rows.Next() {
		var sh Share
		if err := rows.Scan(&sh.FileID, &sh.PermID, &sh.SrcEmail); err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}
