// Loader CLI for bulk loading data into search backends.
//
// Usage:
//
//	loader load ./datasets/wikipedia                    # Load all backends
//	loader load --backend paradedb ./datasets/wikipedia # Load specific backend
//	loader load --pre-only ./datasets/wikipedia          # Load data without post scripts
//	loader drop --backend paradedb ./datasets/wikipedia # Drop tables/indexes
package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	_ "github.com/paradedb/benchmarker" // triggers driver init() via backends.go imports
	"github.com/paradedb/benchmarker/backends"
	"github.com/paradedb/benchmarker/drivers"
	"go.yaml.in/yaml/v3"
)

func main() {
	loadCmd := flag.NewFlagSet("load", flag.ContinueOnError)
	loadBackend := loadCmd.String("backend", "", "Specific backend ("+strings.Join(backends.DefaultNames(), ", ")+")")
	loadOptions := backendFlags(loadCmd)
	loadCmd.Func("exclude-cols", "Comma-separated column names to omit from every matching table", func(value string) error {
		loadOptions.excludeCols = append(loadOptions.excludeCols, strings.Split(value, ",")...)
		return nil
	})
	loadBatchSize := loadCmd.Int("batch-size", 10000, "Batch size for bulk loading")
	loadWorkers := loadCmd.Int("workers", 1, "Number of parallel workers")
	loadPreOnly := loadCmd.Bool("pre-only", false, "Run pre and data load; skip post")
	loadPostOnly := loadCmd.Bool("post-only", false, "Skip pre and data load; only run post (reuses data already in the backend)")

	dropCmd := flag.NewFlagSet("drop", flag.ContinueOnError)
	dropBackend := dropCmd.String("backend", "", "Specific backend to drop")
	dropOptions := backendFlags(dropCmd)

	pullCmd := flag.NewFlagSet("pull", flag.ContinueOnError)
	pullDataset := pullCmd.String("dataset", "", "Dataset name (creates ./datasets/<name>/)")
	pullSource := pullCmd.String("source", "", "Optional S3 config package URL; otherwise use local download.yaml")
	pullMaxBytes := pullCmd.Int64("max-extracted-bytes", 100<<30, "Maximum decompressed archive or CSV size in bytes (default 100 GiB)")
	pullAnonymous := pullCmd.Bool("anonymous", false, "Use anonymous access for public buckets")
	var pullExcludes relativePathList
	pullCmd.Var(&pullExcludes, "exclude", "Relative object path to skip for prefix pulls (repeatable)")

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "help", "-h", "--help":
		printUsage()
		os.Exit(0)

	case "load":
		if err := loadCmd.Parse(os.Args[2:]); err != nil {
			if err == flag.ErrHelp {
				os.Exit(0)
			}
			os.Exit(1)
		}
		if loadCmd.NArg() < 1 {
			fmt.Fprintln(os.Stderr, "Error: dataset directory required")
			fmt.Fprintln(os.Stderr, "Usage: loader load [--backend <name>] <dataset-dir>")
			os.Exit(1)
		}
		if loadCmd.NArg() > 1 {
			fmt.Fprintf(os.Stderr, "Error: unexpected argument: %s\n", loadCmd.Arg(1))
			fmt.Fprintln(os.Stderr, "Usage: loader load [--backend <name>] <dataset-dir>")
			os.Exit(1)
		}
		loadMode, err := selectLoadMode(*loadPreOnly, *loadPostOnly)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		runLoad(loadCmd.Arg(0), *loadBackend, *loadBatchSize, *loadWorkers, loadMode, *loadOptions)

	case "drop":
		if err := dropCmd.Parse(os.Args[2:]); err != nil {
			if err == flag.ErrHelp {
				os.Exit(0)
			}
			os.Exit(1)
		}
		if dropCmd.NArg() < 1 {
			fmt.Fprintln(os.Stderr, "Error: dataset directory required")
			fmt.Fprintln(os.Stderr, "Usage: loader drop [--backend <name>] <dataset-dir>")
			os.Exit(1)
		}
		if dropCmd.NArg() > 1 {
			fmt.Fprintf(os.Stderr, "Error: unexpected argument: %s\n", dropCmd.Arg(1))
			fmt.Fprintln(os.Stderr, "Usage: loader drop [--backend <name>] <dataset-dir>")
			os.Exit(1)
		}
		runDrop(dropCmd.Arg(0), *dropBackend, *dropOptions)

	case "pull":
		if err := pullCmd.Parse(os.Args[2:]); err != nil {
			if err == flag.ErrHelp {
				os.Exit(0)
			}
			os.Exit(1)
		}
		if pullCmd.NArg() > 0 {
			fmt.Fprintf(os.Stderr, "Error: unexpected argument: %s\n", pullCmd.Arg(0))
			fmt.Fprintln(os.Stderr, "Usage: loader pull --dataset <name> [--source s3://bucket/prefix/]")
			os.Exit(1)
		}
		if *pullDataset == "" {
			fmt.Fprintln(os.Stderr, "Error: --dataset is required")
			fmt.Fprintln(os.Stderr, "Usage: loader pull --dataset <name> [--source s3://bucket/prefix/]")
			os.Exit(1)
		}
		if *pullMaxBytes <= 0 {
			fmt.Fprintln(os.Stderr, "Error: --max-extracted-bytes must be positive")
			os.Exit(1)
		}
		runPull(*pullDataset, *pullSource, *pullAnonymous, *pullMaxBytes, pullExcludes)

	default:
		fmt.Fprintf(os.Stderr, "Error: unknown command: %s\n", os.Args[1])
		fmt.Fprintln(os.Stderr, "Run 'loader help' for usage")
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`Loader - Bulk load data into search backends

Usage:
  loader load [--backend <name>] [--exclude-cols <names>] [--batch-size <n>] [--workers <n>] [--pre-only | --post-only] <dataset-dir>
  loader drop [--backend <name>] <dataset-dir>
  loader pull --dataset <name> [--source <s3-url>] [--anonymous] [--exclude <relative-path>]
  loader help

Commands:
  load    Run pre.sql/json, bulk load parquet or CSV data (one file or one per table), run post.sql/json
  drop    Drop tables/indexes for the dataset
  pull    Fetch config and declared S3 assets, or use an existing download.yaml
  help    Show this help message

Default backends:
  ` + strings.Join(backends.DefaultNames(), ", ") + `

Options:
  --backend <name>           Load/drop a backend (default: historical targets)
  --connection <url>         Override the selected backend connection
  --backends-dir <path>      Global manifests (default: ./backends, then embedded)
  --batch-size <n>           Rows per batch (default: 10000)
  --workers <n>              Parallel workers (default: 1)
  --exclude-cols <names>     Omit comma-separated columns from every matching table
  --pre-only                 Run pre scripts and load data; skip post scripts
  --post-only                Skip pre and data load; only run post against existing data
  --max-extracted-bytes <n>  Maximum decompressed archive or CSV bytes (default 107374182400)
  --dataset <name>           Dataset name for pull command
  --source <url>             Optional S3 config package URL (prefix or archive)
  --anonymous                Use anonymous access for public S3 buckets
  --exclude <relative-path>  Skip an object during a prefix pull (repeatable)

Environment Variables:
  PARADEDB_URL       ParadeDB connection string
  POSTGRES_URL       PostgreSQL connection string
  ELASTICSEARCH_URL  Elasticsearch address
  ELASTICSEARCH_API_KEY  Encoded Elasticsearch API key (optional; requires HTTPS)
  OPENSEARCH_URL     OpenSearch address
  CLICKHOUSE_URL     ClickHouse connection string
  MONGODB_URL        MongoDB connection string
  AWS_REGION         AWS region for S3
  AWS_PROFILE        AWS profile to use for credentials

Examples:
  loader load --backend paradedb ./datasets/sample
  loader load --backend paradedb --workers 4 ./datasets/sample
  loader load --backend paradedb --pre-only ./datasets/sample       # load an unindexed heap
  loader load --backend paradedb --post-only ./datasets/sample      # rebuild indexes only
  loader load ./datasets/sample                                    # all backends
  loader drop --backend paradedb ./datasets/sample
  loader pull --dataset large --source s3://mybucket/datasets/large/
  loader pull --dataset large --source s3://mybucket/datasets/large/ --exclude data.csv.gz
  loader pull --dataset test --source s3://fts-bench/datasets/test/ --anonymous
  loader pull --dataset cohere-1m  # uses datasets/cohere-1m/download.yaml
  PARADEDB_URL=postgres://user:pass@host:5432/db loader load --backend paradedb ./datasets/sample`)
}

type backendOptions struct {
	connection  string
	dir         string
	excludeCols []string
}

func backendFlags(fs *flag.FlagSet) *backendOptions {
	opts := &backendOptions{}
	fs.StringVar(&opts.connection, "connection", "", "Connection override for selected backend")
	fs.StringVar(&opts.dir, "backends-dir", "", "Global backend manifest directory")
	return opts
}

func selectLoaders(dataset, name string, options backendOptions) ([]*drivers.CLILoader, error) {
	if name == "" {
		if options.connection != "" || options.dir != "" {
			return nil, fmt.Errorf("--connection and --backends-dir require --backend")
		}
		// Retain the historical default targets, including ParadeDB, without
		// registering extension backends as separate database drivers.
		var loaders []*drivers.CLILoader
		for _, name := range backends.DefaultNames() {
			selected, err := selectLoaders(dataset, name, options)
			if err != nil {
				return nil, err
			}
			loaders = append(loaders, selected...)
		}
		return loaders, nil
	}
	backend, err := backends.Resolve(name, dataset, options.dir)
	if err != nil {
		return nil, err
	}
	connection, err := backend.ResolveConnection(options.connection)
	if err != nil {
		return nil, err
	}
	loader, err := backend.CLILoader(connection)
	if err != nil {
		return nil, err
	}
	return []*drivers.CLILoader{loader}, nil
}

type loadMode int

const (
	loadAll loadMode = iota
	loadPreOnly
	loadPostOnly
)

func selectLoadMode(preOnly, postOnly bool) (loadMode, error) {
	if preOnly && postOnly {
		return loadAll, fmt.Errorf("--pre-only and --post-only cannot be used together")
	}
	if preOnly {
		return loadPreOnly, nil
	}
	if postOnly {
		return loadPostOnly, nil
	}
	return loadAll, nil
}

// excludeColumns narrows the in-memory load schema before any backend runs pre.
func excludeColumns(schema *drivers.Schema, names []string) error {
	tables := schema.TableSchemas()
	for _, part := range names {
		name := strings.TrimSpace(part)
		if name == "" {
			return fmt.Errorf("--exclude-cols contains an empty column name")
		}
		found := false
		for _, table := range tables {
			if _, ok := table.Columns[name]; !ok {
				continue
			}
			if len(table.Columns) == 1 {
				return fmt.Errorf("--exclude-cols would leave table %q without columns", table.Table)
			}
			delete(table.Columns, name)
			found = true
		}
		if !found {
			return fmt.Errorf("unknown or repeated column %q in --exclude-cols", name)
		}
	}
	return nil
}

func runLoad(datasetDir string, backendName string, batchSize int, workers int, mode loadMode, options backendOptions) {
	schema, err := loadSchema(datasetDir)
	if err != nil {
		fmt.Printf("Error loading schema: %v\n", err)
		os.Exit(1)
	}

	if err := excludeColumns(schema, options.excludeCols); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	var tables []tableData
	if mode != loadPostOnly {
		tables, err = resolveTableData(datasetDir, schema)
		if err != nil {
			fmt.Printf("Error locating data file: %v\n", err)
			os.Exit(1)
		}
	}

	loaders, err := selectLoaders(datasetDir, backendName, options)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	ctx := context.Background()
	overallFailed := false

	for _, b := range loaders {
		func(loader *drivers.CLILoader) {
			defer func() {
				if err := loader.Close(); err != nil {
					fmt.Printf("Warning: failed to close %s: %v\n", loader.Name(), err)
				}
			}()

			dir := filepath.Join(datasetDir, loader.Name())
			if _, err := os.Stat(dir); os.IsNotExist(err) {
				fmt.Printf("Skipping %s (no config directory)\n", loader.Name())
				return
			}

			fmt.Printf("\n=== %s ===\n", strings.ToUpper(loader.Name()))

			if err := loader.ValidateSchema(schema); err != nil {
				fmt.Printf("Schema validation FAILED: %v\n", err)
				overallFailed = true
				return
			}

			var start time.Time
			if mode == loadPostOnly {
				fmt.Println("Skipping pre and data load (--post-only)")
			} else {
				fmt.Print("Running pre... ")
				start = time.Now()
				if err := loader.RunPre(ctx, dir, schema); err != nil {
					fmt.Printf("FAILED: %v\n", err)
					overallFailed = true
					return
				}
				fmt.Printf("OK (%.2fs)\n", time.Since(start).Seconds())
			}

			// Load data, one table at a time
			for _, td := range tables {
				if workers > 1 {
					fmt.Printf("Loading %s (batch size: %d, workers: %d)... ", td.label, batchSize, workers)
				} else {
					fmt.Printf("Loading %s (batch size: %d)... ", td.label, batchSize)
				}
				start = time.Now()
				count, err := loader.Load(ctx, td.schema, td.path, batchSize, workers)
				if err != nil {
					fmt.Printf("FAILED: %v\n", err)
					overallFailed = true
					return
				}
				elapsed := time.Since(start).Seconds()
				rate := 0.0
				if elapsed > 0 {
					rate = float64(count) / elapsed
				}
				fmt.Printf("OK (%d rows, %.2fs, %.0f rows/sec)\n", count, elapsed, rate)
			}

			if mode == loadPreOnly {
				fmt.Println("Skipping post (--pre-only)")
				return
			}

			// Run post
			fmt.Print("Running post... ")
			start = time.Now()
			if err := loader.RunPost(ctx, dir, schema); err != nil {
				fmt.Printf("FAILED: %v\n", err)
				overallFailed = true
				return
			}
			fmt.Printf("OK (%.2fs)\n", time.Since(start).Seconds())
		}(b)
	}

	if overallFailed {
		fmt.Println("\nCompleted with errors.")
		os.Exit(1)
	}

	fmt.Println("\nDone!")
}

func runDrop(datasetDir string, backendName string, options backendOptions) {
	schema, err := loadSchema(datasetDir)
	if err != nil {
		fmt.Printf("Error loading schema: %v\n", err)
		os.Exit(1)
	}

	loaders, err := selectLoaders(datasetDir, backendName, options)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	ctx := context.Background()

	for _, b := range loaders {
		fmt.Printf("Dropping %s... ", b.Name())
		if err := b.Drop(ctx, schema); err != nil {
			fmt.Printf("FAILED: %v\n", err)
		} else {
			fmt.Println("OK")
		}
		b.Close()
	}
}

type dataCandidate struct {
	path string
	dir  bool
}

func locateData(candidates []dataCandidate, missing string) (string, error) {
	for _, candidate := range candidates {
		info, err := os.Stat(candidate.path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("checking %s: %w", candidate.path, err)
		}
		if candidate.dir && !info.IsDir() {
			return "", fmt.Errorf("%s exists but is not a directory", candidate.path)
		}
		if !candidate.dir && info.IsDir() {
			return "", fmt.Errorf("%s exists but is a directory", candidate.path)
		}
		if candidate.dir {
			entries, err := os.ReadDir(candidate.path)
			if err != nil {
				return "", err
			}
			found := false
			for _, entry := range entries {
				if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".parquet") {
					found = true
				}
			}
			if !found {
				return "", fmt.Errorf("no parquet shards in %s", candidate.path)
			}
		}
		return candidate.path, nil
	}
	return "", fmt.Errorf("%s", missing)
}

// locateDataFile finds a single-table dataset's data, preferring a single
// parquet file, then CSV, then a data/ directory of parquet shards.
func locateDataFile(datasetDir string) (string, error) {
	if err := rejectLegacyCorpus(datasetDir); err != nil {
		return "", err
	}
	return locateData([]dataCandidate{
		{path: filepath.Join(datasetDir, "data", "data.parquet")},
		{path: filepath.Join(datasetDir, "data", "data.csv")},
		{path: filepath.Join(datasetDir, "data"), dir: true},
	}, fmt.Sprintf("no data/data.parquet, data/data.csv, or data/ parquet shards found in %s", datasetDir))
}

// locateTableDataFile finds one table's data in a multi-table dataset, with
// the same preference order under data/: <table>.parquet, <table>.csv, then a
// <table>/ directory of parquet shards.
func locateTableDataFile(datasetDir, table string) (string, error) {
	dataDir := filepath.Join(datasetDir, "data")
	return locateData([]dataCandidate{
		{path: filepath.Join(dataDir, table+".parquet")},
		{path: filepath.Join(dataDir, table+".csv")},
		{path: filepath.Join(dataDir, table), dir: true},
	}, fmt.Sprintf("no data/%s.parquet, data/%s.csv, or data/%s/ directory found in %s", table, table, table, datasetDir))
}

// tableData pairs one table's schema with the data file it loads from.
type tableData struct {
	schema *drivers.Schema
	path   string
	label  string
}

func resolveTableData(datasetDir string, schema *drivers.Schema) ([]tableData, error) {
	if err := rejectLegacyCorpus(datasetDir); err != nil {
		return nil, err
	}
	if len(schema.Tables) == 0 {
		path, err := locateDataFile(datasetDir)
		if err != nil {
			return nil, err
		}
		return []tableData{{schema: schema, path: path, label: "data"}}, nil
	}
	out := make([]tableData, 0, len(schema.Tables))
	for _, ts := range schema.TableSchemas() {
		path, err := locateTableDataFile(datasetDir, ts.Table)
		if err != nil {
			return nil, err
		}
		out = append(out, tableData{schema: ts, path: path, label: ts.Table})
	}
	return out, nil
}

func loadSchema(datasetDir string) (*drivers.Schema, error) {
	schemaPath := filepath.Join(datasetDir, "schema.yaml")
	// #nosec G304 -- Schema path is selected by the local loader CLI.
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		return nil, fmt.Errorf("reading schema.yaml: %w", err)
	}

	var schema drivers.Schema
	if err := yaml.Unmarshal(data, &schema); err != nil {
		return nil, fmt.Errorf("parsing schema.yaml: %w", err)
	}

	if err := schema.Validate(); err != nil {
		return nil, fmt.Errorf("invalid schema.yaml: %w", err)
	}

	if len(schema.Tables) == 0 && schema.Table == "" {
		schema.Table = "documents"
	}

	return &schema, nil
}

// ============================================================================
// S3 Pull
// ============================================================================

type relativePathList []string

func (paths *relativePathList) String() string {
	return strings.Join(*paths, ",")
}

func (paths *relativePathList) Set(value string) error {
	clean, _, err := resolveDownloadPath(".", "", value)
	if err != nil {
		return fmt.Errorf("invalid relative path %q: %w", value, err)
	}
	*paths = append(*paths, clean)
	return nil
}

func isExcludedPath(path string, excludes []string) bool {
	for _, exclude := range excludes {
		if path == exclude {
			return true
		}
	}
	return false
}

func s3ListPrefix(prefix string) string {
	if prefix == "" {
		return ""
	}
	return strings.TrimSuffix(prefix, "/") + "/"
}

func runPull(datasetName, sourceURL string, anonymous bool, maxExtractedBytes int64, excludes []string) {
	ctx := context.Background()

	var cfg aws.Config
	var err error
	if anonymous {
		cfg, err = config.LoadDefaultConfig(ctx,
			config.WithCredentialsProvider(aws.AnonymousCredentials{}),
			config.WithRegion("us-east-1"),
		)
	} else {
		cfg, err = config.LoadDefaultConfig(ctx)
	}
	if err != nil {
		fmt.Printf("Error loading AWS config: %v\n", err)
		os.Exit(1)
	}

	if err := pullDataset(ctx, s3.NewFromConfig(cfg), "datasets", datasetName, sourceURL, maxExtractedBytes, excludes); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Pulled datasets/%s successfully\n", datasetName)
}

func isCsvGzPath(path string) bool {
	return strings.HasSuffix(path, ".csv.gz")
}

// writePulledObject writes an S3 object into root. Gzipped CSV objects are
// decompressed while streaming and materialized without the .gz suffix so the
// loader can consume them directly without storing a second compressed copy.
func writePulledObject(root *os.Root, destDir, relPath string, src io.Reader, maxBytes int64) (string, int64, error) {
	outputPath := relPath
	compressed := isCsvGzPath(relPath)
	if compressed {
		outputPath = strings.TrimSuffix(relPath, ".gz")
	}
	return writeDownloadFile(root, destDir, outputPath, src, maxBytes, compressed)
}

// Compression follows the source key, not an object's explicit destination.
func writeDownloadFile(root *os.Root, destDir, outputPath string, src io.Reader, maxBytes int64, compressed bool) (string, int64, error) {
	reader := src
	if compressed {
		if maxBytes <= 0 {
			return "", 0, fmt.Errorf("decompression limit must be positive")
		}
		gz, err := gzip.NewReader(src)
		if err != nil {
			return "", 0, fmt.Errorf("opening gzip stream: %w", err)
		}
		defer gz.Close()
		reader = &decompressionBudgetReader{reader: gz, remaining: maxBytes}
	}

	if err := root.MkdirAll(filepath.Dir(outputPath), 0750); err != nil {
		return "", 0, fmt.Errorf("creating directory for %s: %w", outputPath, err)
	}

	localPath := filepath.Join(destDir, outputPath)
	f, err := root.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", 0, fmt.Errorf("creating %s: %w", localPath, err)
	}

	n, copyErr := io.Copy(f, reader)
	closeErr := f.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = root.Remove(outputPath)
		return "", 0, fmt.Errorf("writing %s: %w", localPath, copyErr)
	}

	return outputPath, n, nil
}

func isTarGzKey(key string) bool {
	lower := strings.ToLower(key)
	return strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz")
}

func pullTarGz(ctx context.Context, client s3Downloads, bucket, key string, root *os.Root, maxBytes int64) error {
	resp, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("downloading %s: %w", key, err)
	}
	defer resp.Body.Close()

	return extractTarGzRoot(resp.Body, root, maxBytes)
}

func extractTarGz(src io.Reader, destDir string, maxBytes int64) error {
	if maxBytes <= 0 {
		return fmt.Errorf("decompression limit must be positive")
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return extractTarGzRoot(src, root, maxBytes)
}

func extractTarGzRoot(src io.Reader, root *os.Root, maxBytes int64) error {
	destDir := root.Name()
	gz, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("opening gzip stream: %w", err)
	}
	defer gz.Close()

	// Limit the entire decompressed stream, including skipped entries and tar metadata.
	limited := &decompressionBudgetReader{reader: gz, remaining: maxBytes}
	tr := tar.NewReader(limited)
	var extracted int
	var totalBytes int64

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading tar: %w", err)
		}

		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeDir:
		default:
			return fmt.Errorf("unsupported tar entry type %c: %s", hdr.Typeflag, hdr.Name)
		}

		name := strings.TrimPrefix(strings.TrimSuffix(hdr.Name, "/"), "./")
		if hdr.Typeflag == tar.TypeDir && (name == "." || name == "") {
			continue
		}
		relPath, localPath, err := resolveDownloadPath(destDir, "", name)
		if err != nil {
			return err
		}

		if hdr.Typeflag == tar.TypeDir {
			if err := root.MkdirAll(relPath, 0750); err != nil {
				return fmt.Errorf("creating dir %s: %w", relPath, err)
			}
			continue
		}

		if err := root.MkdirAll(filepath.Dir(relPath), 0750); err != nil {
			return fmt.Errorf("creating dir for %s: %w", relPath, err)
		}

		f, err := root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return fmt.Errorf("creating %s: %w", localPath, err)
		}
		n, err := io.CopyN(f, tr, hdr.Size)
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("writing %s: %w", localPath, err)
		}

		totalBytes += n
		extracted++
		fmt.Printf("  %s (%s)\n", relPath, formatBytes(n))
	}

	// Drain through the same budget to validate the gzip checksum and trailing data.
	if _, err := io.Copy(io.Discard, limited); err != nil {
		return fmt.Errorf("finishing archive: %w", err)
	}

	fmt.Printf("\nStaged: %d files extracted (%.2f MB)\n", extracted, float64(totalBytes)/1024/1024)
	return nil
}

func resolveDownloadPath(destDir, prefix, key string) (string, string, error) {
	if prefix != "" && key != prefix && !strings.HasPrefix(key, prefix+"/") {
		return "", "", fmt.Errorf("key %q does not match prefix %q", key, prefix)
	}

	relPath := strings.TrimPrefix(key, prefix)
	if prefix == "" && strings.HasPrefix(relPath, "/") {
		return "", "", fmt.Errorf("absolute path %q is not allowed", relPath)
	}
	relPath = strings.TrimPrefix(relPath, "/")
	if err := validateRelativePath(relPath, false); err != nil {
		return "", "", err
	}
	cleanRelPath := filepath.Clean(relPath)

	if cleanRelPath == "." || cleanRelPath == "" {
		return "", "", fmt.Errorf("empty output path")
	}
	if filepath.IsAbs(cleanRelPath) || cleanRelPath == ".." || strings.HasPrefix(cleanRelPath, ".."+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("unsafe path %q", relPath)
	}

	localPath := filepath.Join(destDir, cleanRelPath)
	destAbs, err := filepath.Abs(destDir)
	if err != nil {
		return "", "", err
	}
	localAbs, err := filepath.Abs(localPath)
	if err != nil {
		return "", "", err
	}
	if localAbs != destAbs && !strings.HasPrefix(localAbs, destAbs+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("path escapes destination directory")
	}

	return cleanRelPath, localPath, nil
}

func parseS3URL(url string) (bucket, prefix string, err error) {
	if !strings.HasPrefix(url, "s3://") {
		return "", "", fmt.Errorf("invalid S3 URL: must start with s3://")
	}

	path := strings.TrimPrefix(url, "s3://")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) < 1 || parts[0] == "" {
		return "", "", fmt.Errorf("invalid S3 URL: missing bucket name")
	}

	bucket = parts[0]
	if len(parts) > 1 {
		prefix = strings.TrimSuffix(parts[1], "/")
	}
	return bucket, prefix, nil
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

// decompressionBudgetReader fails instead of returning EOF when a decompressed
// stream exceeds its budget, so callers cannot mistake a limit for completion.
type decompressionBudgetReader struct {
	reader    io.Reader
	remaining int64
}

func (r *decompressionBudgetReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.remaining == 0 {
		var probe [1]byte
		n, err := r.reader.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("stream exceeds decompression limit")
		}
		return 0, err
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.reader.Read(p)
	r.remaining -= int64(n)
	return n, err
}
