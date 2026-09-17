package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"text/tabwriter"

	"arkiv/internal/archive"
	"arkiv/internal/bundle"
	"arkiv/internal/catalog"
	"arkiv/internal/config"
	"arkiv/internal/planner"
	"arkiv/internal/remote"
	"arkiv/internal/restore"
	"arkiv/internal/scan"
)

// session bundles the objects most commands need.
type session struct {
	cfg *config.Config
	cat *catalog.Catalog
}

func (s *session) Close() {
	if s.cat != nil {
		s.cat.Close()
	}
}

// newFlagSet returns a flag set carrying the shared -config flag.
func newFlagSet(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	def := os.Getenv("ARKIV_CONFIG")
	if def == "" {
		def = defaultConfigPath
	}
	path := fs.String("config", def, "path to the configuration file")
	return fs, path
}

// open loads the configuration and the catalog.
func open(configPath string) (*session, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no configuration at %s; run `arkiv init` first", configPath)
		}
		return nil, err
	}
	cat, err := catalog.Open(cfg.Database)
	if err != nil {
		return nil, err
	}
	return &session{cfg: cfg, cat: cat}, nil
}

// storage builds a remote client, or returns nil when no bucket is configured.
func storage(ctx context.Context, cfg *config.Config) (*remote.Client, error) {
	if cfg.Storage.Bucket == "" {
		log.Print("no storage.bucket configured: bundles stay in the staging directory")
		return nil, nil
	}
	rc, err := remote.New(ctx, remote.FromConfig(cfg))
	if err != nil {
		return nil, err
	}
	if cfg.Storage.CreateBucket {
		if err := rc.EnsureBucket(ctx); err != nil {
			return nil, err
		}
	} else if err := rc.CheckBucket(ctx); err != nil {
		if errors.Is(err, remote.ErrNotFound) {
			return nil, fmt.Errorf("%w\nSet storage.create_bucket: true to have arkiv create it", err)
		}
		return nil, err
	}
	return rc, nil
}

func cmdInit(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("init")
	force := fs.Bool("force", false, "overwrite an existing configuration file")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}

	if _, err := os.Stat(*configPath); err == nil && !*force {
		return fmt.Errorf("%s already exists; pass -force to overwrite it", *configPath)
	}
	if dir := filepath.Dir(*configPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(*configPath, []byte(config.Example), 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n", *configPath)

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	cat, err := catalog.Open(cfg.Database)
	if err != nil {
		return err
	}
	defer cat.Close()
	fmt.Printf("created catalog %s\n", cfg.Database)
	fmt.Println("\nNext: edit source.roots and storage.bucket, then run `arkiv scan`.")
	return nil
}

func cmdScan(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("scan")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()
	return runScan(s)
}

func runScan(s *session) error {
	if len(s.cfg.Source.Roots) == 0 {
		return errors.New("no source.roots configured")
	}
	if backup, err := s.cat.Backup(); err != nil {
		log.Printf("warning: could not back up the catalog: %v", err)
	} else if backup != "" {
		log.Printf("catalog backed up to %s", backup)
	}

	res, err := scan.Run(s.cat, scan.Options{
		Roots:          s.cfg.Source.Roots,
		Exclude:        s.cfg.Source.Exclude,
		FollowSymlinks: s.cfg.Source.FollowSymlinks,
		MinFileSize:    s.cfg.Source.MinFileSize.Int64(),
		Workers:        s.cfg.Scan.Workers,
		Progress:       func(line string) { log.Print(line) },
	})
	if err != nil {
		return err
	}
	fmt.Printf("\nScan complete in %s\n", res.Duration.Round(1e6))
	fmt.Printf("  files seen      %d (%s)\n", res.Seen, config.HumanSize(res.Bytes))
	fmt.Printf("  hashed now      %d (%s read)\n", res.Hashed, config.HumanSize(res.HashedBytes))
	fmt.Printf("  hashes reused   %d (unchanged size and mtime)\n", res.Reused)
	if res.Errors > 0 {
		fmt.Printf("  errors          %d\n", res.Errors)
	}
	return nil
}

func cmdStatus(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("status")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	st, err := s.cat.Stats()
	if err != nil {
		return err
	}
	fmt.Printf("Catalog %s\n\n", s.cat.Path())
	fmt.Printf("  tracked files     %d (%s)\n", st.Files, config.HumanSize(st.FileBytes))
	fmt.Printf("  hashed            %d\n", st.Hashed)
	fmt.Printf("  unique contents   %d\n", st.UniqueContents)
	fmt.Printf("  archived files    %d\n", st.ArchivedFiles)
	fmt.Printf("  pending files     %d (%s of unique content)\n", st.PendingFiles, config.HumanSize(st.PendingBytes))
	fmt.Printf("\n  bundles           %d (%d uploaded, %s stored)\n", st.Bundles, st.Uploaded, config.HumanSize(st.BundleBytes))
	fmt.Printf("\n  target bundle size %s, compression %s, provider %s\n",
		s.cfg.Bundle.TargetSize, s.cfg.Bundle.Compression, s.cfg.Storage.Provider)
	return nil
}

func cmdPlan(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("plan")
	flush := fs.Bool("flush", false, "include bundles that did not reach bundle.min_size")
	max := fs.Int("max", 0, "plan at most N bundles")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	a := archive.New(s.cat, s.cfg, nil)
	groups, err := a.Plan(archive.RunOptions{Flush: *flush, MaxBundles: *max})
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		fmt.Println("Nothing to pack.")
		fmt.Println("Either everything is archived already, or the pending files do not reach bundle.min_size (try -flush).")
		return nil
	}
	printPlan(groups, s.cfg)
	return nil
}

func printPlan(groups []planner.Group, cfg *config.Config) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "BUNDLE\tFILES\tSIZE\tNOTE")
	for i, g := range groups {
		note := ""
		if g.Oversize {
			note = fmt.Sprintf("oversize: one file of %s exceeds the %s target", config.HumanSize(g.TotalSize), cfg.Bundle.TargetSize)
		}
		fmt.Fprintf(w, "%d\t%d\t%s\t%s\n", i+1, len(g.Contents), config.HumanSize(g.TotalSize), note)
	}
	w.Flush()
	fmt.Printf("\n%d bundles, %d files, %s total\n",
		len(groups), planner.TotalFiles(groups), config.HumanSize(planner.TotalSize(groups)))
}

func cmdPack(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("pack")
	flush := fs.Bool("flush", false, "include bundles that did not reach bundle.min_size")
	max := fs.Int("max", 0, "pack at most N bundles")
	upload := fs.Bool("upload", false, "upload each bundle as soon as it is packed")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	var rc *remote.Client
	if *upload {
		if rc, err = storage(ctx, s.cfg); err != nil {
			return err
		}
	}
	return runPack(ctx, s, rc, archive.RunOptions{Flush: *flush, MaxBundles: *max, Upload: *upload && rc != nil})
}

func runPack(ctx context.Context, s *session, rc *remote.Client, opts archive.RunOptions) error {
	a := archive.New(s.cat, s.cfg, rc)
	res, err := a.Run(ctx, opts)
	if err != nil {
		return err
	}
	if len(res.Bundles) == 0 {
		fmt.Println("Nothing to pack.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "\nBUNDLE\tFILES\tCONTENT\tSTORED\tSTATE\tOBJECT")
	for _, b := range res.Bundles {
		state := "packed"
		if b.Uploaded {
			state = "uploaded"
			if b.StorageClass != "" {
				state += " " + b.StorageClass
			}
		}
		fmt.Fprintf(w, "%d\t%d\t%s\t%s\t%s\t%s\n", b.Seq, b.Files,
			config.HumanSize(b.PlainBytes), config.HumanSize(b.CipherBytes), state, b.ObjectKey)
	}
	w.Flush()
	fmt.Printf("\n%d bundles in %s\n", len(res.Bundles), res.Duration.Round(1e6))
	fmt.Println("Bundle keys are stored in the catalog; keep it safe. `arkiv keys` prints them.")
	return nil
}

func cmdUpload(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("upload")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	rc, err := storage(ctx, s.cfg)
	if err != nil {
		return err
	}
	if rc == nil {
		return errors.New("no storage.bucket configured")
	}
	reports, err := archive.New(s.cat, s.cfg, rc).UploadStaged(ctx)
	if err != nil {
		return err
	}
	if len(reports) == 0 {
		fmt.Println("No staged bundles are waiting to be uploaded.")
		return nil
	}
	for _, b := range reports {
		fmt.Printf("bundle %d uploaded to %s (%s)\n", b.Seq, b.ObjectKey, config.HumanSize(b.CipherBytes))
	}
	return nil
}

func cmdArchive(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("archive")
	flush := fs.Bool("flush", false, "include bundles that did not reach bundle.min_size")
	max := fs.Int("max", 0, "pack at most N bundles")
	noScan := fs.Bool("no-scan", false, "skip the scanning phase")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	if !*noScan {
		if err := runScan(s); err != nil {
			return err
		}
	}
	rc, err := storage(ctx, s.cfg)
	if err != nil {
		return err
	}
	return runPack(ctx, s, rc, archive.RunOptions{Flush: *flush, MaxBundles: *max, Upload: rc != nil})
}

func cmdFind(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("find")
	all := fs.Bool("all", false, "include files that have not been archived yet")
	limit := fs.Int("limit", 200, "maximum number of matches to print")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("usage: arkiv find [-all] QUERY")
	}
	query := fs.Arg(0)

	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	matches, err := s.cat.Find(query, !*all, *limit)
	if err != nil {
		return err
	}
	if len(matches) == 0 {
		fmt.Printf("No catalogued file matches %q.\n", query)
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "BUNDLE\tSTATE\tSIZE\tOBJECT\tFILE")
	for _, m := range matches {
		if !m.Archived {
			fmt.Fprintf(w, "-\tpending\t%s\t-\t%s\n", config.HumanSize(m.Size), m.Path)
			continue
		}
		note := m.Path
		if m.ArchivedAs != m.Path {
			// The content was packed under a different, identical file.
			note = fmt.Sprintf("%s (stored as %s)", m.Path, m.ArchivedAs)
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", m.BundleSeq, m.BundleState, config.HumanSize(m.Size), m.ObjectKey, note)
	}
	w.Flush()
	fmt.Printf("\n%d matches. Use `arkiv fetch %q -o DIR` to pull them back.\n", len(matches), query)
	return nil
}

func cmdBundles(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("bundles")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	bundles, err := s.cat.Bundles()
	if err != nil {
		return err
	}
	if len(bundles) == 0 {
		fmt.Println("No bundles yet.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SEQ\tSTATE\tFILES\tCONTENT\tSTORED\tCLASS\tOBJECT")
	for _, b := range bundles {
		class := b.StorageClass
		if class == "" {
			class = "-"
		}
		flag := ""
		if b.Oversize {
			flag = " *"
		}
		fmt.Fprintf(w, "%d%s\t%s\t%d\t%s\t%s\t%s\t%s\n", b.Seq, flag, b.State, b.FileCount,
			config.HumanSize(b.PlainBytes), config.HumanSize(b.CipherBytes), class, b.ObjectKey)
	}
	w.Flush()
	fmt.Println("\n* marks an oversize bundle: a single file larger than the target size.")
	return nil
}

func cmdManifest(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("manifest")
	remoteRead := fs.Bool("remote", false, "read the manifest from object storage instead of the catalog")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	seq, err := seqArg(fs, "manifest")
	if err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	if *remoteRead {
		rc, err := storage(ctx, s.cfg)
		if err != nil {
			return err
		}
		m, err := restore.New(s.cat, s.cfg, rc).Manifest(ctx, seq)
		if err != nil {
			return err
		}
		fmt.Printf("bundle %d (%s), packed %s, compression %s\n\n", seq, m.BundleID,
			m.CreatedAt.Format("2006-01-02 15:04:05"), m.Compression)
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "POS\tSIZE\tSHA256\tPATH")
		for _, e := range m.Entries {
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", e.Position, config.HumanSize(e.Size), e.SHA256[:16], e.Path)
		}
		w.Flush()
		return nil
	}

	b, err := s.cat.BundleBySeq(seq)
	if err != nil {
		return fmt.Errorf("no bundle %d: %w", seq, err)
	}
	entries, err := s.cat.BundleEntries(b.ID)
	if err != nil {
		return err
	}
	fmt.Printf("bundle %d (%s), state %s, object %s\n\n", b.Seq, b.BundleID, b.State, b.ObjectKey)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "POS\tSIZE\tSHA256\tPATH")
	for i, e := range entries {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", i, config.HumanSize(e.Size), e.Hash[:16], e.Path)
	}
	w.Flush()
	return nil
}

func cmdFetch(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("fetch")
	out := fs.String("o", "restored", "directory to restore files into")
	whole := fs.Bool("all", false, "extract every file in a matched bundle, not just the matches")
	flatten := fs.Bool("flatten", false, "write restored files directly into the output directory")
	doRestore := fs.Bool("restore", false, "request a Glacier restore for objects that are not readable yet")
	keep := fs.Bool("keep", false, "keep downloaded bundle files in the cache directory")
	days := fs.Int("days", 7, "how many days a restored copy should stay available")
	tier := fs.String("tier", "Standard", "Glacier retrieval tier: Standard, Bulk or Expedited")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("usage: arkiv fetch [-o DIR] QUERY")
	}
	query := fs.Arg(0)

	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	rc, err := storage(ctx, s.cfg)
	if err != nil {
		return err
	}
	f := restore.New(s.cat, s.cfg, rc)
	res, err := f.Fetch(ctx, query, restore.Options{
		OutputDir:     *out,
		WholeBundle:   *whole,
		Flatten:       *flatten,
		AutoRestore:   *doRestore,
		KeepDownloads: *keep,
		RestoreDays:   int32(*days),
		Tier:          remote.RestoreTier(*tier),
	})
	if err != nil {
		return err
	}
	if res.Matched == 0 {
		fmt.Printf("No archived file matches %q. Try `arkiv find -all %q`.\n", query, query)
		return nil
	}
	printRestore(res, *out)
	return nil
}

func printRestore(res *restore.Result, outDir string) {
	fmt.Printf("%d matching files across %d bundles\n\n", res.Matched, len(res.Bundles))
	for _, b := range res.Bundles {
		switch {
		case b.NeedsRestore:
			fmt.Printf("  bundle %d: %s\n", b.Seq, b.Note)
		default:
			fmt.Printf("  bundle %d: %d files restored from %s\n", b.Seq, b.Extracted, b.Source)
		}
	}
	if res.Files > 0 {
		fmt.Printf("\nRestored %d files (%s) into %s\n", res.Files, config.HumanSize(res.Bytes), outDir)
	}
}

func cmdFetchBundle(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("fetch-bundle")
	out := fs.String("o", "restored", "directory to restore files into")
	flatten := fs.Bool("flatten", false, "write restored files directly into the output directory")
	doRestore := fs.Bool("restore", false, "request a Glacier restore for objects that are not readable yet")
	keep := fs.Bool("keep", false, "keep the downloaded bundle file in the cache directory")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	seq, err := seqArg(fs, "fetch-bundle")
	if err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	rc, err := storage(ctx, s.cfg)
	if err != nil {
		return err
	}
	outcome, err := restore.New(s.cat, s.cfg, rc).FetchBundle(ctx, seq, restore.Options{
		OutputDir:     *out,
		Flatten:       *flatten,
		AutoRestore:   *doRestore,
		KeepDownloads: *keep,
	})
	if err != nil {
		return err
	}
	if outcome.NeedsRestore {
		fmt.Printf("bundle %d: %s\n", outcome.Seq, outcome.Note)
		return nil
	}
	fmt.Printf("bundle %d: restored %d files (%s) from %s into %s\n",
		outcome.Seq, outcome.Extracted, config.HumanSize(outcome.Bytes), outcome.Source, *out)
	return nil
}

func cmdVerify(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("verify")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	seq, err := seqArg(fs, "verify")
	if err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	b, err := s.cat.BundleBySeq(seq)
	if err != nil {
		return fmt.Errorf("no bundle %d: %w", seq, err)
	}
	key, err := decodeBundleKey(b.KeyB64)
	if err != nil {
		return err
	}

	var reader io.Reader
	if b.LocalPath != "" {
		f, err := os.Open(b.LocalPath)
		if err == nil {
			defer f.Close()
			reader = f
			fmt.Printf("verifying staged bundle %s\n", b.LocalPath)
		}
	}
	if reader == nil {
		rc, err := storage(ctx, s.cfg)
		if err != nil {
			return err
		}
		if rc == nil {
			return errors.New("bundle is not staged locally and no storage is configured")
		}
		body, _, err := rc.Get(ctx, b.ObjectKey)
		if err != nil {
			return err
		}
		defer body.Close()
		reader = body
		fmt.Printf("verifying %s from object storage\n", b.ObjectKey)
	}

	res, err := bundle.Verify(reader, key)
	if err != nil {
		return fmt.Errorf("bundle %d failed verification: %w", seq, err)
	}
	fmt.Printf("bundle %d verified: %d files, %s, every checksum matches its manifest\n",
		seq, len(res.Restored), config.HumanSize(res.Bytes))
	return nil
}

func cmdKeys(ctx context.Context, args []string) error {
	fs, configPath := newFlagSet("keys")
	if err := fs.Parse(permute(fs, args)); err != nil {
		return err
	}
	s, err := open(*configPath)
	if err != nil {
		return err
	}
	defer s.Close()

	bundles, err := s.cat.Bundles()
	if err != nil {
		return err
	}
	only := int64(-1)
	if fs.NArg() > 0 {
		if only, err = parseSeq(fs.Arg(0)); err != nil {
			return err
		}
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SEQ\tBUNDLE ID\tKEY (base64, AES-256)\tOBJECT")
	for _, b := range bundles {
		if only >= 0 && b.Seq != only {
			continue
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", b.Seq, b.BundleID, b.KeyB64, b.ObjectKey)
	}
	w.Flush()
	fmt.Println("\nWithout these keys the bundles cannot be opened. Back up the catalog.")
	return nil
}

func seqArg(fs *flag.FlagSet, name string) (int64, error) {
	if fs.NArg() < 1 {
		return 0, fmt.Errorf("usage: arkiv %s SEQ", name)
	}
	return parseSeq(fs.Arg(0))
}

func parseSeq(s string) (int64, error) {
	var n int64
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, fmt.Errorf("%q is not a bundle number", s)
	}
	return n, nil
}

func decodeBundleKey(b64 string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("decoding the bundle key: %w", err)
	}
	if len(key) != bundle.KeySize {
		return nil, fmt.Errorf("bundle key is %d bytes, want %d", len(key), bundle.KeySize)
	}
	return key, nil
}
