package engine

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"dmsx/internal/scratch"
)

func dumpPostgresLogical(ctx context.Context, src Source, output io.Writer) (Format, error) {
	pass, err := writePGPass(src)
	if err != nil {
		return Format{}, err
	}
	defer pass.remove()
	args := postgresDumpArgs(src)
	env := []string{"PGPASSFILE=" + pass.path}
	if src.SSL {
		env = append(env, "PGSSLMODE=require")
	} else {
		env = append(env, "PGSSLMODE=disable")
	}
	if err := run(ctx, "pg_dump", args, env, nil, output); err != nil {
		return Format{}, fmt.Errorf("pg_dump: %s", redact(err.Error(), src.Password))
	}
	return Format{Name: "pg-custom", Extension: ".dump", CompressInPipeline: false}, nil
}

// postgresDumpArgs are the arguments for one pg_dump run. The schema include
// and the table exclude flags stay on the dump command.
func postgresDumpArgs(src Source) []string {
	args := []string{
		"-Fc",
		"--no-password",
		"-h", src.Host,
		"-p", strconv.Itoa(src.Port),
		"-U", src.User,
		"-d", src.Database,
		"--verbose",
	}
	for _, schema := range src.IncludeSchemas {
		args = append(args, "-n", schema)
	}
	for _, table := range src.ExcludeTables {
		args = append(args, "--exclude-table="+table)
	}
	for _, table := range src.ExcludeTableData {
		args = append(args, "--exclude-table-data="+table)
	}
	return append(args, postgresCompressArgs(src.Version)...)
}

func postgresCompressArgs(version string) []string {
	major := majorOf(version)
	if major >= 16 || major == 0 && strings.Contains(strings.ToLower(version), "zstd") {
		if major >= 16 {
			return []string{"--compress=zstd:5"}
		}
	}
	if major > 0 && major < 16 {
		return []string{"-Z", "5"}
	}
	// Unknown servers get gzip, which every supported pg_dump accepts.
	return []string{"-Z", "5"}
}

func majorOf(version string) int {
	version = strings.TrimSpace(version)
	if version == "" {
		return 0
	}
	head, _, _ := strings.Cut(version, ".")
	n, err := strconv.Atoi(head)
	if err != nil {
		return 0
	}
	return n
}

func dumpPostgresPhysical(ctx context.Context, src Source, output io.Writer) (Format, error) {
	codec := physicalCodec(src.PhysicalCodec)
	manifestReader, manifestWriter := io.Pipe()
	var files []ManifestFile
	var walkErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		files, walkErr = WalkBaseBackupTar(manifestReader, codec)
		_ = manifestReader.Close()
	}()

	stderr, err := runBaseBackup(ctx, src, codec, io.MultiWriter(output, manifestWriter))
	_ = manifestWriter.Close()
	<-done
	if err != nil {
		return Format{}, fmt.Errorf("pg_basebackup: %s", redact(err.Error(), src.Password))
	}
	if walkErr != nil {
		return Format{}, fmt.Errorf("walk base backup for manifest: %w", walkErr)
	}
	lsn := ParseBaseBackupLSN(stderr)
	format := Format{
		Name: "pg-base-" + codec, Extension: ".tar", CompressInPipeline: false,
		StartLSN: lsn.StartLSN, StopLSN: lsn.StopLSN, TimelineID: lsn.TimelineID,
	}
	if src.SystemID != 0 && lsn.StartLSN != "" && lsn.StopLSN != "" {
		manifest, buildErr := BuildBackupManifest(files, src.SystemID, lsn.TimelineID, lsn.StartLSN, lsn.StopLSN)
		if buildErr != nil {
			return Format{}, buildErr
		}
		format.Manifest = manifest
	}
	return format, nil
}

func physicalCodec(name string) string {
	switch strings.ToLower(name) {
	case "gzip":
		return "server-gzip:6"
	case "none":
		return "none"
	default:
		return "server-zstd:5"
	}
}

func runBaseBackup(ctx context.Context, src Source, codec string, output io.Writer) (string, error) {
	pass, err := writePGPass(src)
	if err != nil {
		return "", err
	}
	defer pass.remove()
	args := []string{
		"--pgdata=-",
		"--format=tar",
		"--compress=" + codec,
		"--wal-method=fetch",
		"--checkpoint=fast",
		"--no-manifest",
		"--label=dmsx",
		"--no-password",
		"--verbose",
		"-h", src.Host,
		"-p", strconv.Itoa(src.Port),
		"-U", src.User,
	}
	if src.IncrementalManifest != "" {
		args = append(args, "--incremental="+src.IncrementalManifest)
	}
	env := []string{"PGPASSFILE=" + pass.path}
	if src.SSL {
		env = append(env, "PGSSLMODE=require")
	} else {
		env = append(env, "PGSSLMODE=disable")
	}
	return runCapture(ctx, "pg_basebackup", args, env, nil, output, 64<<10)
}

// restorePostgres loads a custom-format dump.
//
// The list of objects is read first, because the list is what drops extensions
// and user mappings so a target without them can still load. pg_restore -L
// reads that list from a file and the archive from its input, so neither pass
// needs a local copy of the dump: the stored object is opened twice.
//
// Parallel restore is the one case that needs a seekable archive, so it stages
// the dump under the data directory after checking the free space there, and
// removes it when the load ends.
func restorePostgres(ctx context.Context, src Source, open OpenStream) (RestoreStats, error) {
	pass, err := writePGPass(src)
	if err != nil {
		return RestoreStats{}, err
	}
	defer pass.remove()
	env := pgEnv(src, pass.path)
	dir, cleanup, err := scratch.Dir("pgrestore")
	if err != nil {
		return RestoreStats{}, err
	}
	defer cleanup()

	list, err := readRestoreTOC(ctx, open, env)
	if err != nil {
		return RestoreStats{}, err
	}
	toc := filepath.Join(dir, "toc.list")
	if err := os.WriteFile(toc, []byte(filterRestoreTOC(list)), 0o600); err != nil {
		return RestoreStats{}, err
	}

	if src.Parallel <= 1 {
		body, err := open()
		if err != nil {
			return RestoreStats{}, err
		}
		defer body.Close()
		if err := run(ctx, "pg_restore", postgresRestoreArgs(src, toc, ""), env, body, io.Discard); err != nil {
			return RestoreStats{}, err
		}
		return RestoreStats{Streamed: true}, nil
	}

	archive := filepath.Join(dir, "backup.dump")
	staged, err := stageArchive(ctx, archive, src.ArchiveBytes, open)
	if err != nil {
		return RestoreStats{}, err
	}
	if err := run(ctx, "pg_restore", postgresRestoreArgs(src, toc, archive), env, nil, io.Discard); err != nil {
		return RestoreStats{}, err
	}
	return RestoreStats{StagedBytes: staged, StagingDir: dir}, nil
}

// readRestoreTOC runs pg_restore -l over one open of the stored dump.
func readRestoreTOC(ctx context.Context, open OpenStream, env []string) (string, error) {
	body, err := open()
	if err != nil {
		return "", err
	}
	defer body.Close()
	var listed strings.Builder
	if _, err := runCapture(ctx, "pg_restore", []string{"-l"}, env, body, &listed, 64<<10); err != nil {
		return "", err
	}
	return listed.String(), nil
}

// stageArchive copies the stored dump into path for a restore that needs a
// seekable archive. It refuses when the data directory cannot hold it, so a
// full disk fails before the copy rather than halfway through.
func stageArchive(ctx context.Context, path string, declared int64, open OpenStream) (int64, error) {
	if free, err := freeSpace(filepath.Dir(path)); err == nil && declared > 0 && declared > free {
		return 0, fmt.Errorf("a parallel restore needs %d bytes for the archive and %s has %d free", declared, filepath.Dir(path), free)
	}
	body, err := open()
	if err != nil {
		return 0, err
	}
	defer body.Close()
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	written, err := io.Copy(f, body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, err
	}
	if declared > 0 && written != declared {
		return 0, fmt.Errorf("the archive is %d bytes and the run recorded %d", written, declared)
	}
	return written, nil
}

func pgEnv(src Source, passPath string) []string {
	mode := "disable"
	if src.SSL {
		mode = "require"
	}
	return []string{"PGPASSFILE=" + passPath, "PGSSLMODE=" + mode}
}

// postgresRestoreArgs leaves object ownership and grants to the restoring role.
// A single job wraps the load in one transaction. Parallel jobs cannot.
func postgresRestoreArgs(src Source, tocPath, archivePath string) []string {
	jobs := src.Parallel
	if jobs < 1 {
		jobs = 1
	}
	if jobs > 32 {
		jobs = 32
	}
	args := []string{
		"--no-password",
		"-h", src.Host,
		"-p", strconv.Itoa(src.Port),
		"-U", src.User,
		"-d", src.Database,
		"--no-owner",
		"--no-acl",
	}
	if jobs > 1 {
		args = append(args, "-j", strconv.Itoa(jobs))
	} else {
		args = append(args, "--single-transaction")
	}
	if tocPath != "" {
		args = append(args, "-L", tocPath)
	}
	if archivePath != "" {
		args = append(args, archivePath)
	}
	return args
}

// filterRestoreTOC drops extension and user-mapping entries from a pg_restore -l list.
func filterRestoreTOC(list string) string {
	var out strings.Builder
	for _, line := range strings.Split(list, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		upper := strings.ToUpper(trimmed)
		if !strings.HasPrefix(trimmed, ";") && (strings.Contains(upper, " EXTENSION ") || strings.Contains(upper, " USER MAPPING ")) {
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String()
}

type pgpass struct{ path, dir string }

// PreparePGPass writes a mode-0600 password file and returns its path plus a
// cleanup that removes the temp directory.
func PreparePGPass(src Source) (path string, cleanup func(), err error) {
	p, err := writePGPass(src)
	if err != nil {
		return "", func() {}, err
	}
	return p.path, p.remove, nil
}

func writePGPass(src Source) (*pgpass, error) {
	dir, cleanup, err := scratch.Dir("pgpass")
	if err != nil {
		return nil, err
	}
	password := strings.ReplaceAll(src.Password, `\`, `\\`)
	password = strings.ReplaceAll(password, `:`, `\:`)
	line := fmt.Sprintf("%s:%d:%s:%s:%s\n", src.Host, src.Port, src.Database, src.User, password)
	path := filepath.Join(dir, "pgpass")
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		cleanup()
		return nil, err
	}
	return &pgpass{path: path, dir: dir}, nil
}

func (p *pgpass) remove() { os.RemoveAll(p.dir) }
