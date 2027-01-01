package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/joho/godotenv"

	"github.com/Silo-Server/silo-server/internal/backup"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/envutil"
	"github.com/Silo-Server/silo-server/internal/s3client"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/migrations"
)

const backupCommandUsage = `usage:
  silo backup restore --from <backup> [--database-only] [--accept-lost-credentials] [--accept-superuser]
                      [--keep-redis] [-env .env]
      Replace the live database (DATABASE_URL) and restore files into the live storage, then
      clear the Redis database Silo uses (FLUSHDB) unless --keep-redis.
      Stop Silo on every server and turn off automatic restarts first. Accounts, roles, and
      passwords go back to the backup's; before the swap it names the accounts that change.
  silo backup restore --from <backup> --into <database URL> (--blobs-into <dir | s3://bucket/prefix> | --database-only)
                      [--accept-lost-credentials] [--accept-superuser] [-env .env]
      Restore into a new, empty database and a separate location; nothing live changes.
  silo backup restore --recover <time> [-env .env]
      Finish a replace that stopped, from silo-restore-<time>.journal in this directory.
  silo backup verify --from <backup> --scratch <database URL> [--accept-lost-credentials]
                     [--accept-superuser] [-env .env]
      Restore into an empty scratch database and check it against the manifest.
  silo backup decrypt <file | s3://bucket/key> [-o <file | ->] [-env .env]
      Write the plaintext of an encrypted backup object (db.dump.age, blobs.tar.age,
      restore-set.tar.age), with the SECRET_KEY of the server that took it.
  A --into or --scratch URL must not carry a password: set PGPASSWORD, or use ~/.pgpass.
  Connect --into and --scratch as a role that is not a superuser and owns only that database.
  A backup this SECRET_KEY cannot authenticate needs --accept-lost-credentials, and is never
  loaded as a superuser (including the replace's DATABASE_URL role) without --accept-superuser.

<backup> is a backup folder on this computer, or s3://bucket/<key prefix>/backups/<server-id>/<id>
in a bucket. An encrypted backup is decrypted with SECRET_KEY as it is fetched into a
working folder in the current directory, which needs room for about the backup's size.
A bucket is reached with ` + backupS3EnvUsage

// The bucket a backup command reads from or restores into. Nothing comes
// from the database being replaced.
const (
	envBackupS3Endpoint  = "SILO_BACKUP_S3_ENDPOINT"
	envBackupS3Region    = "SILO_BACKUP_S3_REGION"
	envBackupS3AccessKey = "SILO_BACKUP_S3_ACCESS_KEY"
	envBackupS3SecretKey = "SILO_BACKUP_S3_SECRET_KEY" //nolint:gosec // G101: the variable's name, not a credential
	envBackupS3PathStyle = "SILO_BACKUP_S3_PATH_STYLE"

	backupS3EnvUsage = envBackupS3Endpoint + ", " + envBackupS3Region + ", " + envBackupS3AccessKey + ", " +
		envBackupS3SecretKey + ", and " + envBackupS3PathStyle + " (true or false), from the environment or the .env file " +
		"(the keys can come from files named by their _FILE variants)"
)

// acceptSuperuserUsage describes --accept-superuser.
const acceptSuperuserUsage = "load a backup this SECRET_KEY cannot authenticate as a PostgreSQL superuser"

// The `silo backup` subcommands.
const (
	backupRestoreCommand = "restore"
	backupVerifyCommand  = "verify"
	backupDecryptCommand = "decrypt"
)

// runBackupMain runs `silo backup ...` for main. The first SIGINT or SIGTERM
// cancels the command, which stops what it is doing and runs its cleanup
// (the working folder with decrypted files, a decrypt's .partial file, a
// swap's rollback) before returning; a second signal exits at once.
func runBackupMain(args []string, out, errOut io.Writer) error {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-signals:
			// The default handling is back, so the next signal ends the
			// process.
			signal.Stop(signals)
			_, _ = fmt.Fprintln(errOut, interruptNotice())
			cancel()
		case <-ctx.Done():
		}
	}()
	return runBackupCommand(ctx, args, out)
}

// swapJournal is the journal time of a swap-mode restore or recovery under
// way in this process: from then on, stopping can leave the databases
// closed.
var swapJournal atomic.Pointer[string]

// interruptNotice is what the first interrupt prints. During a swap it says
// what stopping at once risks and the command that finishes the swap.
func interruptNotice() string {
	if stamp := swapJournal.Load(); stamp != nil {
		return fmt.Sprintf("Interrupted: finishing or rolling back the restore, which can take a few minutes. "+
			"Interrupting again stops at once and may leave the databases closed; then run: silo backup restore --recover %s", *stamp)
	}
	return "Interrupted: cleaning up. Interrupt again to stop at once."
}

// runBackupCommand runs `silo backup ...`, the offline full restore and the
// restore drill. Full restore is a command, not an API operation: it replaces
// the database the API server runs on.
func runBackupCommand(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(backupCommandUsage)
	}
	switch args[0] {
	case backupRestoreCommand:
		return runBackupRestore(ctx, args[1:], out)
	case backupVerifyCommand:
		return runBackupVerify(ctx, args[1:], out)
	case backupDecryptCommand:
		return runBackupDecrypt(ctx, args[1:], out)
	default:
		return errors.New(backupCommandUsage)
	}
}

type backupRestoreFlags struct {
	envFile, from, into, blobsInto, recoverTime string
	databaseOnly, acceptLostCredentials         bool
	keepRedis, acceptSuperuser                  bool
}

func parseBackupRestoreFlags(args []string) (backupRestoreFlags, error) {
	var f backupRestoreFlags
	flags := flag.NewFlagSet("backup "+backupRestoreCommand, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&f.envFile, "env", ".env", "path to .env file")
	flags.StringVar(&f.from, "from", "", "backup folder")
	flags.StringVar(&f.into, "into", "", "empty database to restore into (separate mode)")
	flags.StringVar(&f.blobsInto, "blobs-into", "", "directory for the restored files (separate mode)")
	flags.BoolVar(&f.databaseOnly, "database-only", false, "skip files")
	flags.BoolVar(&f.acceptLostCredentials, "accept-lost-credentials", false, "restore a backup taken with another SECRET_KEY; the encrypted settings this key cannot read are cleared and listed")
	flags.BoolVar(&f.keepRedis, "keep-redis", false, "leave Redis as it is after a replace")
	flags.BoolVar(&f.acceptSuperuser, "accept-superuser", false, acceptSuperuserUsage)
	flags.StringVar(&f.recoverTime, "recover", "", "finish an interrupted replace from its journal")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return f, errors.New(backupCommandUsage)
	}
	switch {
	case f.recoverTime != "":
		if f.from != "" || f.into != "" || f.blobsInto != "" || f.databaseOnly || f.acceptLostCredentials || f.keepRedis || f.acceptSuperuser {
			return f, errors.New("--recover takes no other options\n" + backupCommandUsage)
		}
	case f.from == "":
		return f, errors.New("--from is required\n" + backupCommandUsage)
	case !localOrS3(f.from):
		return f, errors.New("--from must be a local backup folder or an s3:// address")
	case f.blobsInto != "" && f.into == "":
		return f, errors.New("--blobs-into needs --into\n" + backupCommandUsage)
	case f.into != "" && f.blobsInto == "" && !f.databaseOnly:
		return f, errors.New("--into needs --blobs-into, or --database-only\n" + backupCommandUsage)
	case f.into != "" && f.databaseOnly && f.blobsInto != "":
		return f, errors.New("--blobs-into and --database-only exclude each other")
	case f.blobsInto != "" && !localOrS3(f.blobsInto):
		return f, errors.New("--blobs-into must be a local directory or an s3:// address")
	case f.into != "" && backup.HasSecret(f.into):
		return f, passwordOnCommandLine("--into")
	}
	return f, nil
}

// blobTarget opens --blobs-into when it names a bucket; a directory (or
// nothing) returns nil, and the restore writes to the directory.
func blobTarget(where string) (blobstore.Store, error) {
	bucket, prefix, isS3, err := parseS3Address(where)
	if !isS3 || err != nil {
		return nil, err
	}
	client, err := backupS3Client(bucket, prefix)
	if err != nil {
		return nil, err
	}
	return blobstore.NewS3(client), nil
}

// localOrS3 accepts a local path or an s3:// address, and no other scheme.
func localOrS3(where string) bool {
	_, _, isS3, err := parseS3Address(where)
	return isS3 && err == nil || !strings.Contains(where, "://")
}

// parseS3Address splits s3://bucket/key into its bucket and key, with the
// key's slashes trimmed. isS3 is false for anything else.
func parseS3Address(where string) (bucket, key string, isS3 bool, err error) {
	rest, ok := strings.CutPrefix(where, "s3://")
	if !ok {
		return "", "", false, nil
	}
	bucket, key, _ = strings.Cut(rest, "/")
	if bucket == "" {
		return "", "", true, fmt.Errorf("%s names no bucket", where)
	}
	return bucket, strings.Trim(key, "/"), true, nil
}

// backupS3Client opens bucket with the credentials in the environment. The
// access and secret keys can each come from the file their _FILE variant names.
func backupS3Client(bucket, keyPrefix string) (*s3client.Client, error) {
	endpoint := os.Getenv(envBackupS3Endpoint)
	if endpoint == "" {
		return nil, fmt.Errorf("%s is required to reach s3://%s; set %s", envBackupS3Endpoint, bucket, backupS3EnvUsage)
	}
	pathStyle := false
	if raw := os.Getenv(envBackupS3PathStyle); raw != "" {
		var err error
		if pathStyle, err = strconv.ParseBool(raw); err != nil {
			return nil, fmt.Errorf("%s must be true or false", envBackupS3PathStyle)
		}
	}
	accessKey, err := backupSecretEnv(envBackupS3AccessKey)
	if err != nil {
		return nil, err
	}
	secretKey, err := backupSecretEnv(envBackupS3SecretKey)
	if err != nil {
		return nil, err
	}
	return backup.S3Config{
		Endpoint: endpoint, Region: os.Getenv(envBackupS3Region), Bucket: bucket, KeyPrefix: keyPrefix,
		AccessKey: accessKey, SecretKey: secretKey, PathStyle: pathStyle,
	}.Client(), nil
}

// passwordOnCommandLine refuses a database URL that carries a secret in a
// flag: any account on the host can read a running command's arguments.
// PostgreSQL reads the password from PGPASSWORD or a password file, and a
// client key's passphrase from a service file, instead.
func passwordOnCommandLine(flagName string) error {
	return fmt.Errorf("%s carries a database password or key passphrase, which other accounts on this computer can read from the process list; "+
		"leave it out of the URL and set PGPASSWORD or put it in ~/.pgpass (PGPASSFILE), and put an sslpassword in a service file (PGSERVICEFILE)", flagName)
}

// optionalCipher is the cipher of masterKey, or nil without one.
func optionalCipher(masterKey []byte) (*secret.Cipher, error) {
	if len(masterKey) == 0 {
		return nil, nil
	}
	return secret.New(masterKey)
}

func runBackupRestore(ctx context.Context, args []string, out io.Writer) error {
	f, err := parseBackupRestoreFlags(args)
	if err != nil {
		return err
	}
	_ = godotenv.Load(f.envFile)
	if f.recoverTime != "" {
		return runBackupRecover(ctx, f.recoverTime, out)
	}
	masterKey, keyCheck, err := backupMasterKey(true)
	if err != nil {
		return err
	}
	// Read the remaining secret inputs before openBackupSource fetches or
	// decrypts the backup: a missing or conflicting _FILE variable stops here
	// rather than after downloading the backup or swapping the database.
	liveURL, redisURL, blobStore, err := restoreTargetEnv(f)
	if err != nil {
		return err
	}
	src, validate, cleanup, err := openBackupSource(ctx, f.from, sourceOptions{
		masterKey: masterKey, keyCheck: keyCheck, acceptLostCredentials: f.acceptLostCredentials, databaseOnly: f.databaseOnly,
	}, out)
	if err != nil {
		return err
	}
	defer cleanup()
	validate.AcceptSuperuser = f.acceptSuperuser
	// Validation copies the objects it checks to a private directory and
	// every step reads those; they go when the command ends, failed or not.
	// A restore that went ahead stays a success when they cannot be removed.
	defer func() { _ = closeSource(src, out) }()
	if f.into != "" {
		loader, err := separateLoader(ctx, src.Manifest, f.into)
		if err != nil {
			return err
		}
		return runSeparateRestore(ctx, f, src, loader, validate, masterKey, liveURL, blobStore, out)
	}
	cipher, err := secret.New(masterKey)
	if err != nil {
		return err
	}
	ctl, err := backup.ConnectControl(ctx, liveURL)
	if err != nil {
		return err
	}
	defer closeControl(ctx, ctl)
	loader, err := restoreLoader(ctx, src.Manifest, ctl.Conn)
	if err != nil {
		return err
	}
	// Every connection the restore opens to the live database carries the
	// control's application name, so the checks that no other client is
	// connected leave out one of its own that is still closing.
	if liveURL, err = backup.WithApplicationName(liveURL, ctl.OwnApplicationName()); err != nil {
		return err
	}
	// The live deployment's storage, read from its configuration before
	// anything changes. The journal keeps the storage so --recover never
	// reopens a database to find it.
	var storeConfig backup.StoreConfig
	if !f.databaseOnly {
		cfg, err := liveConfigFromDatabase(ctx, liveURL, cipher)
		if err != nil {
			return fmt.Errorf("reading the live blob storage settings: %w", err)
		}
		storeConfig = backupStoreConfig(cfg)
	}
	workDir, err := os.Getwd()
	if err != nil {
		return err
	}
	journalKey, err := secret.RestoreJournalKey(masterKey)
	if err != nil {
		return err
	}
	if err := backup.RestoreSwap(ctx, src, loader, ctl, backup.SwapOptions{
		Validate: validate, LiveURL: liveURL, DatabaseOnly: f.databaseOnly,
		StoreConfig: storeConfig, OpenStores: storesFromConfig, Cipher: cipher, JournalKey: journalKey,
		RestoredSettings: plainSettings, WorkDir: workDir, Out: out,
		Journaled: func(stamp string) { swapJournal.Store(&stamp) },
	}); err != nil {
		return err
	}
	clearRedisAfterRestore(ctx, restoredRedisPlan(ctx, f.keepRedis, liveURL, redisURL, cipher), dialRedis, out)
	return nil
}

// restoreTargetEnv reads the target database, Redis, and separate-mode bucket
// credentials a restore needs before openBackupSource fetches or decrypts.
func restoreTargetEnv(f backupRestoreFlags) (liveURL, redisURL string, blobStore blobstore.Store, err error) {
	if f.into != "" {
		if liveURL, err = backupSecretEnv(envDatabaseURL); err != nil {
			return "", "", nil, err
		}
		if blobStore, err = blobTarget(f.blobsInto); err != nil {
			return "", "", nil, err
		}
		return liveURL, "", blobStore, nil
	}
	if liveURL, err = liveDatabaseURL(); err != nil {
		return "", "", nil, err
	}
	if f.keepRedis {
		return liveURL, "", nil, nil
	}
	if redisURL, err = backupSecretEnv(envRedisURL); err != nil {
		return "", "", nil, err
	}
	return liveURL, redisURL, nil, nil
}

// restoredRedisPlan picks the Redis to clear once the restored database is
// live: the one the servers started on it will use. REDIS_URL, when set,
// wins, as it does at startup; otherwise the restored database names it.
// When that read fails the plan clears nothing and says so, because the
// Redis the live database named before the swap need not be the restored
// server's.
func restoredRedisPlan(ctx context.Context, keep bool, liveURL, redisURL string, cipher *secret.Cipher) redisPlan {
	if keep {
		return redisPlan{keep: true}
	}
	if redisURL != "" {
		return redisPlan{config: config.RedisConfig{}.WithBootstrapURL(redisURL)}
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	cfg, err := liveConfigFromDatabase(readCtx, liveURL, cipher)
	if err != nil {
		return redisPlan{readErr: err}
	}
	return redisPlan{config: cfg.Redis}
}

// runSeparateRestore restores into --into and --blobs-into, aimed away
// from the live server named by DATABASE_URL, when set.
func runSeparateRestore(ctx context.Context, f backupRestoreFlags, src *backup.Source, loader backup.PGLoader,
	validate backup.ValidateOptions, masterKey []byte, liveURL string, blobStore blobstore.Store, out io.Writer) error {
	opts := backup.SeparateOptions{
		Validate: validate, Into: f.into, BlobsInto: f.blobsInto, BlobStore: blobStore,
		DatabaseOnly: f.databaseOnly, Out: out, LiveURL: liveURL,
	}
	var err error
	if opts.Cipher, err = optionalCipher(masterKey); err != nil {
		return err
	}
	if opts.LiveURL != "" && !f.databaseOnly && opts.BlobStore == nil {
		opts.LiveBlobRoots = liveBlobRoots(ctx, opts.LiveURL, opts.Cipher)
	}
	if _, err := backup.RestoreSeparate(ctx, src, loader, opts); err != nil {
		return err
	}
	if !f.keepRedis {
		_, _ = fmt.Fprintln(out, separateRestoreRedisNote)
	}
	return nil
}

// liveBlobRoots is the live server's local file storage, which a separate
// restore must not write into, read from its settings when it can be. The
// restore also requires an empty directory, so a failed read leaves that
// check in force.
func liveBlobRoots(ctx context.Context, liveURL string, cipher *secret.Cipher) []string {
	readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cfg, err := liveConfigFromDatabase(readCtx, liveURL, cipher)
	if err != nil {
		return nil
	}
	return []string{cfg.Artwork.LocalPath}
}

// closeControl closes the control connection after the command's context
// may have been canceled, with a bound so a stalled close cannot keep the
// command from exiting.
func closeControl(ctx context.Context, ctl *backup.PGControl) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = ctl.Close(closeCtx)
}

func runBackupRecover(ctx context.Context, stamp string, out io.Writer) error {
	swapJournal.Store(&stamp)
	masterKey, _, err := backupMasterKey(true)
	if err != nil {
		return err
	}
	cipher, err := secret.New(masterKey)
	if err != nil {
		return err
	}
	liveURL, err := liveDatabaseURL()
	if err != nil {
		return err
	}
	workDir, err := os.Getwd()
	if err != nil {
		return err
	}
	ctl, err := backup.ConnectControl(ctx, liveURL)
	if err != nil {
		return err
	}
	defer closeControl(ctx, ctl)
	// Neither database is opened: the journal holds the storage
	// configuration, and the control connection reads which database is
	// which from pg_database.
	journalKey, err := secret.RestoreJournalKey(masterKey)
	if err != nil {
		return err
	}
	if err := backup.RecoverSwap(ctx, backup.JournalPath(workDir, stamp), ctl, cipher, journalKey, liveURL, storesFromConfig, out); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "If the restore went ahead, run FLUSHDB on the Redis database Silo uses before starting Silo.")
	return nil
}

func runBackupVerify(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("backup "+backupVerifyCommand, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	envFile := flags.String("env", ".env", "path to .env file")
	from := flags.String("from", "", "backup folder")
	scratch := flags.String("scratch", "", "empty scratch database URL")
	acceptLostCredentials := flags.Bool("accept-lost-credentials", false, "verify a backup this SECRET_KEY cannot authenticate")
	acceptSuperuser := flags.Bool("accept-superuser", false, acceptSuperuserUsage)
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *from == "" || *scratch == "" {
		return errors.New(backupCommandUsage)
	}
	if backup.HasSecret(*scratch) {
		return passwordOnCommandLine("--scratch")
	}
	_ = godotenv.Load(*envFile)
	// The drill runs anywhere: without SECRET_KEY it only cannot say whether
	// the key matches, and cannot read an encrypted backup.
	masterKey, keyCheck, err := backupMasterKey(false)
	if err != nil {
		return err
	}
	src, validate, cleanup, err := openBackupSource(ctx, *from, sourceOptions{
		masterKey: masterKey, keyCheck: keyCheck, acceptLostCredentials: *acceptLostCredentials,
	}, out)
	if err != nil {
		return err
	}
	defer cleanup()
	validate.AcceptSuperuser = *acceptSuperuser
	loader, err := separateLoader(ctx, src.Manifest, *scratch)
	if err == nil {
		err = backup.VerifyBackup(ctx, src, loader, *scratch, validate, out)
	}
	return errors.Join(err, closeSource(src, out))
}

// runBackupDecrypt writes the plaintext of one encrypted backup object. With
// the manifest beside it, it refuses a key other than the backup's before
// reading anything, and checks the stored bytes against the manifest.
func runBackupDecrypt(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("backup "+backupDecryptCommand, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	envFile := flags.String("env", ".env", "path to .env file")
	output := flags.String("o", "", "plaintext file, or - for standard output")
	// The input comes first or last; flag stops at the first argument.
	var input string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		input, args = args[0], args[1:]
	}
	if err := flags.Parse(args); err != nil {
		return errors.New(backupCommandUsage)
	}
	if input == "" && flags.NArg() == 1 {
		input = flags.Arg(0)
	} else if flags.NArg() != 0 || input == "" {
		return errors.New(backupCommandUsage)
	}
	_ = godotenv.Load(*envFile)
	masterKey, _, err := backupMasterKey(true)
	if err != nil {
		return err
	}
	key, err := backup.NewArchiveKey(masterKey)
	if err != nil {
		return err
	}
	objects, name, err := decryptInput(input)
	if err != nil {
		return err
	}
	target := *output
	if target == "" {
		plain, ok := strings.CutSuffix(name, backup.EncryptedSuffix)
		if !ok || plain == "" {
			return errors.New("the input has no .age suffix; name the output with -o")
		}
		// A local file's plaintext lands beside it; an object's in the
		// current directory.
		target = plain
		if _, _, isS3, _ := parseS3Address(input); !isS3 {
			target = filepath.Join(filepath.Dir(input), plain)
		}
	}
	if target == "-" {
		return backup.DecryptObject(ctx, objects, name, key, out)
	}
	if err := backup.DecryptObjectToFile(ctx, objects, name, key, target); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Wrote %s.\n", target)
	return err
}

// decryptInput splits a decrypt input into its folder and object name.
func decryptInput(input string) (backup.Objects, string, error) {
	bucket, key, isS3, err := parseS3Address(input)
	if err != nil {
		return nil, "", err
	}
	if !isS3 {
		return backup.DirObjects(filepath.Dir(input)), filepath.Base(input), nil
	}
	dir, name := path.Split(key)
	if name == "" {
		return nil, "", fmt.Errorf("%s names no object", input)
	}
	client, err := backupS3Client(bucket, "")
	if err != nil {
		return nil, "", err
	}
	return backup.BucketObjects{Client: client, Prefix: strings.TrimSuffix(dir, "/")}, name, nil
}

// liveDatabaseURL reads DATABASE_URL, the database a replace or recovery
// works on.
func liveDatabaseURL() (string, error) {
	liveURL, err := backupSecretEnv(envDatabaseURL)
	if err != nil {
		return "", err
	}
	if liveURL == "" {
		return "", errors.New("DATABASE_URL is required (set in .env or environment)")
	}
	return liveURL, nil
}

// backupMasterKey reads SECRET_KEY and its check value.
func backupMasterKey(required bool) ([]byte, string, error) {
	key, usedVar, err := envutil.LookupSecret(os.Getenv, envSecretKey)
	if err != nil {
		return nil, "", err
	}
	if key == "" && !required {
		return nil, "", nil
	}
	if len(key) < secret.MinMasterKeyLen {
		return nil, "", fmt.Errorf("%s is required (>=%d chars): the key the backup's server used", usedVar, secret.MinMasterKeyLen)
	}
	check, err := secret.KeyCheckValue([]byte(key))
	return []byte(key), check, err
}

// sourceOptions say how openBackupSource reads a backup: the key, whether
// another key's unencrypted backup is accepted, and whether only the
// database is restored, so blobs.tar is not fetched.
type sourceOptions struct {
	masterKey                           []byte
	keyCheck                            string
	acceptLostCredentials, databaseOnly bool
}

// findBackupTools discovers pg_dump and pg_restore; tests replace it.
var findBackupTools = backup.FindTools

// restoreTools finds the pair that restores m into a server of targetMajor (0
// when not known), refusing one too old to read the backup.
func restoreTools(ctx context.Context, m *backup.Manifest, targetMajor int) (backup.Tools, error) {
	tools, err := findBackupTools(ctx, backup.RestoreToolsMajor(m, targetMajor))
	if err != nil {
		return backup.Tools{}, err
	}
	return tools, backup.CheckRestoreTools(tools, m)
}

// restoreLoader loads m with the pg_restore that suits the server conn is on.
func restoreLoader(ctx context.Context, m *backup.Manifest, conn *pgx.Conn) (backup.PGLoader, error) {
	major, err := backup.ServerMajor(ctx, conn)
	if err != nil {
		return backup.PGLoader{}, err
	}
	tools, err := restoreTools(ctx, m, major)
	return backup.PGLoader{Tools: tools}, err
}

// separateLoader is restoreLoader for the server of the database at target.
func separateLoader(ctx context.Context, m *backup.Manifest, target string) (backup.PGLoader, error) {
	conn, err := pgx.Connect(ctx, target)
	if err != nil {
		return backup.PGLoader{}, fmt.Errorf("connecting to the database to restore into: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	return restoreLoader(ctx, m, conn)
}

// closeSource removes the private copies validation made of src, warning
// prominently, with the directory to delete, when it cannot.
func closeSource(src *backup.Source, out io.Writer) error {
	err := src.Close()
	if err != nil {
		_, _ = fmt.Fprintf(out, "\nWARNING: could not remove the private copies of the backup's database dump and files: %v\nThey hold the backup's data; delete that directory now.\n", err)
	}
	return err
}

// openBackupSource opens the backup at from: a local folder in place, or,
// for an encrypted backup or one in a bucket, a plaintext copy fetched into
// a working folder in the current directory, which cleanup removes.
func openBackupSource(ctx context.Context, from string, so sourceOptions, out io.Writer) (*backup.Source, backup.ValidateOptions, func(), error) {
	fail := func(err error) (*backup.Source, backup.ValidateOptions, func(), error) {
		return nil, backup.ValidateOptions{}, func() {}, err
	}
	var objects backup.Objects = backup.DirObjects(from)
	bucket, prefix, remote, err := parseS3Address(from)
	if err != nil {
		return fail(err)
	}
	if remote {
		client, err := backupS3Client(bucket, "")
		if err != nil {
			return fail(err)
		}
		objects = backup.BucketObjects{Client: client, Prefix: prefix}
	}
	m, err := backup.ReadSourceManifest(ctx, objects, from)
	if err != nil {
		return fail(err)
	}
	// Checked before anything is fetched; restoreLoader picks the pair the
	// restore runs, once it knows the target server.
	if _, err := restoreTools(ctx, m, 0); err != nil {
		return fail(err)
	}
	carried, err := database.MigrationVersions(migrations.FS, "sql")
	if err != nil {
		return fail(err)
	}
	validate := backup.ValidateOptions{KeyCheck: so.keyCheck, BinaryMigrations: carried, AcceptLostCredentials: so.acceptLostCredentials}
	if so.masterKey != nil {
		if validate.ManifestKey, err = secret.BackupManifestKey(so.masterKey); err != nil {
			return fail(err)
		}
	}
	if len(carried) > 0 {
		validate.BinaryGooseVersion = carried[len(carried)-1]
	}
	if !remote && !m.Encrypted {
		return &backup.Source{Dir: from, Manifest: m}, validate, func() {}, nil
	}
	if remote && !m.Encrypted {
		return fail(backup.ErrPlaintextInBucket)
	}
	var key *backup.ArchiveKey
	if len(so.masterKey) > 0 {
		if key, err = backup.NewArchiveKey(so.masterKey); err != nil {
			return fail(err)
		}
	}
	if err := backup.CheckKey(m, key); err != nil {
		return fail(err)
	}
	// Before anything is fetched: Validate checks it again, but a manifest
	// this key cannot authenticate is refused without downloading the
	// objects it names.
	if _, err := validate.CheckManifest(m); err != nil {
		return fail(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(err)
	}
	// The folder holds decrypted user data, so only this user may read it
	// (MkdirTemp makes it 0700; the files in it are 0600). It is removed
	// when the command ends, an interrupt included (runBackupMain).
	workDir, err := os.MkdirTemp(cwd, "silo-backup-"+m.ID+"-")
	if err != nil {
		return fail(fmt.Errorf("making a working folder for the backup: %w", err))
	}
	cleanup := func() { _ = os.RemoveAll(workDir) }
	if err := os.Chmod(workDir, 0o700); err != nil { //nolint:gosec // G302: a directory, which needs its search bit
		cleanup()
		return fail(err)
	}
	src, err := backup.FetchSource(ctx, objects, m, backup.FetchOptions{Key: key, WorkDir: workDir, DatabaseOnly: so.databaseOnly, Out: out})
	if err != nil {
		cleanup()
		return fail(err)
	}
	return src, validate, cleanup, nil
}

// liveConfigFromDatabase reads the configuration a database's settings
// hold, the way the server reads it at startup: the blob storage and Redis
// a replace works with.
func liveConfigFromDatabase(ctx context.Context, dbURL string, cipher *secret.Cipher) (*config.Config, error) {
	pool, err := database.NewPoolForRole(ctx, config.DatabaseConfig{URL: dbURL, MaxConnections: 2}, "application")
	if err != nil {
		return nil, err
	}
	defer database.ClosePool(pool)
	settings, err := serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(pool), cipher).GetAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the settings: %w", err)
	}
	cfg, err := config.LoadFromDB(settings)
	if err != nil {
		return nil, err
	}
	normalizeLoadedConfig(cfg)
	return cfg, nil
}

func backupStoreConfig(cfg *config.Config) backup.StoreConfig {
	bucket := func(endpoint, region, name, prefix, access, secretKey string, pathStyle bool) *backup.BucketConfig {
		if name == "" {
			return nil
		}
		return &backup.BucketConfig{Endpoint: endpoint, Region: region, Bucket: name, KeyPrefix: prefix, AccessKey: access, SecretKey: secretKey, PathStyle: pathStyle}
	}
	pub, priv := cfg.S3.Public, cfg.S3.Private
	return backup.StoreConfig{
		Backend: cfg.Artwork.StorageBackend, LocalPath: cfg.Artwork.LocalPath,
		Public:  bucket(pub.Endpoint, pub.Region, pub.Bucket, pub.KeyPrefix, pub.AccessKey, pub.SecretKey, pub.PathStyle),
		Private: bucket(priv.Endpoint, priv.Region, priv.Bucket, priv.KeyPrefix, priv.AccessKey, priv.SecretKey, priv.PathStyle),
	}
}

// storesFromConfig opens the stores a StoreConfig names without recording
// anything or changing bucket settings: a restore must not write to the
// database it reads, and reconfiguring a bucket is the server's business.
func storesFromConfig(ctx context.Context, sc backup.StoreConfig) (blobstore.Stores, error) {
	client := func(role string, b *backup.BucketConfig) *s3client.Client {
		if b == nil {
			return nil
		}
		return s3client.NewClient(s3client.BucketConfig{Role: role, Endpoint: b.Endpoint, Region: b.Region, Bucket: b.Bucket,
			KeyPrefix: b.KeyPrefix, AccessKey: b.AccessKey, SecretKey: b.SecretKey, PathStyle: b.PathStyle})
	}
	stores, _, err := blobstore.Open(ctx, blobstore.Options{
		Backend: sc.Backend, LocalPath: sc.LocalPath,
		S3: client("metadata", sc.Public), S3Private: client("operational", sc.Private),
	})
	return stores, err
}

// plainSettings reads settings without decrypting: the storage identity rows
// a swap compares are not encrypted, and a backup taken with another key
// must still be checkable.
func plainSettings(ctx context.Context, dbURL string) (map[string]string, error) {
	pool, err := database.NewPoolForRole(ctx, config.DatabaseConfig{URL: dbURL, MaxConnections: 1}, "application")
	if err != nil {
		return nil, err
	}
	defer database.ClosePool(pool)
	return serversettings.NewServerSettingsRepo(pool).GetAll(ctx)
}

// runSecretCommand runs `silo secret check`: it reads a SECRET_KEY and prints
// its check value, the one every backup manifest records, so an operator can
// confirm which key a backup needs without showing the key. The key comes from
// the first line of stdin, so one pasted at a prompt is checked at Enter, or
// with --file from a key file read the way SECRET_KEY_FILE is.
func runSecretCommand(args []string, in io.Reader, out io.Writer) error {
	const usage = `usage: printf %s "$SECRET_KEY" | silo secret check, or silo secret check --file "$SECRET_KEY_FILE"`
	if len(args) == 0 || args[0] != "check" {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet("secret check", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	file := flags.String("file", "", "read the key from this file, as SECRET_KEY_FILE does")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		return errors.New(usage)
	}
	var key string
	if *file != "" {
		// SECRET_KEY_FILE's own lookup, so the key and every refusal match startup.
		fileVar := envSecretKey + envutil.SecretFileSuffix
		var err error
		if key, _, err = envutil.LookupSecret(func(name string) string {
			if name == fileVar {
				return *file
			}
			return ""
		}, envSecretKey); err != nil {
			return err
		}
	} else {
		line, err := bufio.NewReader(io.LimitReader(in, 64<<10)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		key = strings.TrimRight(line, "\r\n")
	}
	check, err := secret.KeyCheckValue([]byte(key))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, check)
	return err
}

// backupSecretEnv reads a secret the backup commands take from the
// environment, or from the file its _FILE variant names, as the server does.
func backupSecretEnv(name string) (string, error) {
	value, _, err := envutil.LookupSecret(os.Getenv, name)
	return value, err
}
