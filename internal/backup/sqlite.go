package backup

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite" // the driver used to check a restored database
)

const snapshotName = "snapshot.db"

var (
	errSQLiteHash    = errors.New("the SQLite snapshot does not match its hash in the manifest")
	errSQLiteDamaged = errors.New("the SQLite snapshot failed its integrity check")
	errSQLiteForeign = errors.New("the SQLite snapshot holds something that WireLog does not create")
)

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err //nolint:wrapcheck // a transparent reader must pass io.EOF through
}

// backupSQLite takes a consistent copy with VACUUM INTO and checks it, so that a
// damaged database fails its backup instead of replacing the good ones. Then it
// hashes, compresses and uploads the copy in one pass.
func backupSQLite(ctx context.Context, db *sql.DB, tempDir string, bucket *Bucket, id string) (SQLiteFile, error) {
	var out SQLiteFile
	path := filepath.Join(tempDir, snapshotName)
	err := removeIfPresent(path)
	if err != nil {
		return out, err
	}
	defer func() { reportRemove(path) }()
	_, err = db.ExecContext(ctx, "VACUUM INTO ?", path)
	if err != nil {
		return out, fmt.Errorf("copy the SQLite database: %w", err)
	}
	err = checkSQLite(ctx, path)
	if err != nil {
		return out, err
	}
	f, err := os.Open(path) //nolint:gosec // path is inside the data directory
	if err != nil {
		return out, fmt.Errorf("open the SQLite copy: %w", err)
	}
	defer closeQuietly(f)

	hash := sha256.New()
	pipeReader, pipeWriter := io.Pipe()
	compressed := &countingReader{r: pipeReader}
	size := make(chan int64, 1)
	go func() {
		zip := gzip.NewWriter(pipeWriter)
		n, copyErr := io.Copy(zip, io.TeeReader(f, hash))
		size <- n
		pipeWriter.CloseWithError(errors.Join(copyErr, zip.Close()))
	}()
	err = bucket.putStream(ctx, backupsKey+id+"/"+sqliteObject, compressed)
	// Unblocks the compressor if the upload gave up early.
	closeQuietly(pipeReader)
	out.Bytes = <-size
	if err != nil {
		return out, err
	}
	out.CompressedBytes = compressed.n
	out.SHA256 = hex.EncodeToString(hash.Sum(nil))
	return out, nil
}

// restoreSQLite downloads the snapshot and puts it in place only after its hash
// and checkSQLite both pass.
func restoreSQLite(ctx context.Context, bucket *Bucket, m *Manifest, tempDir, target string) error {
	path := filepath.Join(tempDir, snapshotName)
	defer func() { reportRemove(path) }() // unless it was moved into place
	err := downloadSQLite(ctx, bucket, m, path)
	if err != nil {
		return err
	}
	err = checkSQLite(ctx, path)
	if err != nil {
		return err
	}
	err = os.Rename(path, target)
	if err != nil {
		return fmt.Errorf("place the SQLite database: %w", err)
	}
	return nil
}

func downloadSQLite(ctx context.Context, bucket *Bucket, m *Manifest, path string) error {
	body, err := bucket.open(ctx, backupsKey+m.ID+"/"+sqliteObject)
	if err != nil {
		return err
	}
	defer closeQuietly(body)
	zip, err := gzip.NewReader(io.LimitReader(body, m.SQLite.CompressedBytes))
	if err != nil {
		return fmt.Errorf("%w: %w", errSQLiteHash, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // path is inside the data directory
	if err != nil {
		return fmt.Errorf("create the SQLite database: %w", err)
	}
	hash := sha256.New()
	// One byte over the expected size is enough to prove a mismatch.
	n, copyErr := io.Copy(io.MultiWriter(f, hash), io.LimitReader(zip, m.SQLite.Bytes+1))
	if copyErr == nil {
		copyErr = f.Sync()
	}
	closeErr := f.Close()
	if copyErr != nil {
		return fmt.Errorf("download the SQLite snapshot: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("write the SQLite database: %w", closeErr)
	}
	if n != m.SQLite.Bytes || hex.EncodeToString(hash.Sum(nil)) != m.SQLite.SHA256 {
		return errSQLiteHash
	}
	return nil
}

// checkSQLite proves that a copy is whole and holds only tables and indexes. A
// trigger, a view or a virtual table from a bucket that somebody else can write to
// would run with everything WireLog may do.
func checkSQLite(ctx context.Context, path string) error {
	// Not mode=ro: SQLite does not check constraints in a file it cannot write.
	options := url.Values{
		"_defensive": {"true"}, "_pragma": {"trusted_schema(OFF)", "cell_size_check(ON)", "query_only(ON)"},
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: options.Encode()}).String())
	if err != nil {
		return fmt.Errorf("open the restored SQLite database: %w", err)
	}
	defer closeQuietly(db)
	// A virtual table has no pages of its own.
	var foreign int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema
		WHERE type NOT IN ('table', 'index') OR coalesce(rootpage, 0) = 0`).Scan(&foreign)
	if err != nil {
		return fmt.Errorf("%w: %w", errSQLiteDamaged, err)
	}
	if foreign > 0 {
		return errSQLiteForeign
	}
	var result string
	err = db.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result)
	if err != nil {
		return fmt.Errorf("%w: %w", errSQLiteDamaged, err)
	}
	if result != "ok" {
		return fmt.Errorf("%w: %s", errSQLiteDamaged, result)
	}
	return nil
}

func removeIfPresent(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove an old SQLite copy: %w", err)
	}
	return nil
}
