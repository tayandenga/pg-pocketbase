// Command pgpb-backup converts between PostgreSQL and PocketBase archives.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"

	"github.com/tayandenga/pg-pocketbase/pgbackup"
)

const usage = `usage: pgpb-backup export --output FILE [options]
       pgpb-backup import --input FILE [options]

Read the PostgreSQL URL from PG_URL or POSTGRES_URL. Use --s3 with
PB_S3_ENDPOINT, PB_S3_BUCKET, PB_S3_REGION, PB_S3_ACCESS_KEY, PB_S3_SECRET
and optionally PB_S3_FORCE_PATH_STYLE. Only import trusted backups.`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, os.Args[1:], os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "pgpb-backup:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(out, usage)
		if len(args) == 0 {
			return errors.New("command required")
		}
		return nil
	}
	var o pgbackup.Options
	var file string
	flags := flag.NewFlagSet("pgpb-backup", flag.ContinueOnError)
	// Never echo an unrecognized argument or a malformed flag value.
	flags.SetOutput(io.Discard)
	flags.Usage = func() {}
	switch args[0] {
	case "export":
		flags.StringVar(&file, "output", "", "destination archive (required)")
	case "import":
		flags.StringVar(&file, "input", "", "source archive (required)")
		flags.IntVar(&o.MaxEntries, "max-entries", 0, "maximum ZIP entries (0 for unlimited)")
		flags.Int64Var(&o.MaxExpandedBytes, "max-bytes", 0, "maximum total bytes extracted (0 for unlimited)")
		flags.BoolVar(&o.Force, "force", false, "replace existing PocketBase data and logs")
	default:
		return errors.New("expected export or import")
	}
	base := flags.String("pg-url-env", "", "environment variable for the base PostgreSQL URL")
	data := flags.String("data-url-env", "", "environment variable for the full data database URL")
	aux := flags.String("aux-url-env", "", "environment variable for the full auxiliary database URL")
	flags.StringVar(&o.DataDB, "data-db", "pb_data", "data database name")
	flags.StringVar(&o.AuxDB, "aux-db", "pb_auxiliary", "auxiliary database name")
	flags.StringVar(&o.LogTenant, "log-tenant", "", "export or replace logs only for this tenant (requires --include-logs)")
	flags.BoolVar(&o.IncludeLogs, "include-logs", false, "copy log entries")
	flags.StringVar(&o.StorageDir, "storage-dir", "", "local storage directory")
	s3 := flags.Bool("s3", false, "copy files from or to S3")
	access := flags.String("s3-access-key-env", "PB_S3_ACCESS_KEY", "environment variable for S3 access key")
	secret := flags.String("s3-secret-env", "PB_S3_SECRET", "environment variable for S3 secret key")
	err := flags.Parse(args[1:])
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, usage)
		flags.SetOutput(out)
		flags.PrintDefaults()
		return nil
	}
	if err != nil || flags.NArg() != 0 {
		return errors.New("invalid arguments (use --help)")
	}
	if file == "" {
		return errors.New("archive path required")
	}
	if *base == "" {
		o.URL = os.Getenv("PG_URL")
		if o.URL == "" {
			o.URL = os.Getenv("POSTGRES_URL")
		}
	}
	for key, dst := range map[*string]*string{base: &o.URL, data: &o.DataURL, aux: &o.AuxURL} {
		if *key != "" {
			*dst = os.Getenv(*key)
			if *dst == "" {
				return errors.New("specified PostgreSQL URL variable is empty")
			}
		}
	}
	if *s3 {
		cfg := &pgbackup.S3Config{
			Endpoint: os.Getenv("PB_S3_ENDPOINT"), Bucket: os.Getenv("PB_S3_BUCKET"),
			Region: os.Getenv("PB_S3_REGION"), AccessKey: os.Getenv(*access), Secret: os.Getenv(*secret),
		}
		if v := os.Getenv("PB_S3_FORCE_PATH_STYLE"); v != "" {
			cfg.ForcePathStyle, err = strconv.ParseBool(v)
			if err != nil {
				return errors.New("invalid PB_S3_FORCE_PATH_STYLE")
			}
		}
		o.S3 = cfg
	}
	if args[0] == "export" {
		return pgbackup.Export(ctx, file, o)
	}
	return pgbackup.Import(ctx, file, o)
}
