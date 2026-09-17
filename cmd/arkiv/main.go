// Command arkiv keeps an append-only catalog of local files and archives them
// into encrypted, compressed bundles in S3-compatible object storage.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
)

const defaultConfigPath = "arkiv.yaml"

type command struct {
	name    string
	summary string
	usage   string
	run     func(ctx context.Context, args []string) error
}

var commands []command

func init() {
	commands = []command{
		{"init", "create a configuration file and an empty catalog", "[-config FILE] [-force]", cmdInit},
		{"scan", "walk the source roots and hash new or changed files", "[-config FILE]", cmdScan},
		{"status", "show catalog and bundle statistics", "[-config FILE]", cmdStatus},
		{"plan", "show how pending files would be grouped into bundles", "[-config FILE] [-flush] [-max N]", cmdPlan},
		{"pack", "pack pending files into encrypted bundles", "[-config FILE] [-flush] [-max N] [-upload]", cmdPack},
		{"upload", "upload bundles that were packed but never uploaded", "[-config FILE]", cmdUpload},
		{"archive", "scan, pack and upload in one pass", "[-config FILE] [-flush] [-max N]", cmdArchive},
		{"find", "show which bundle holds the files matching a name", "[-config FILE] [-all] QUERY", cmdFind},
		{"bundles", "list every bundle in the catalog", "[-config FILE]", cmdBundles},
		{"manifest", "list the files inside a bundle", "[-config FILE] SEQ", cmdManifest},
		{"fetch", "download and unpack the bundles holding matching files", "[-config FILE] [-o DIR] [-all] [-restore] QUERY", cmdFetch},
		{"fetch-bundle", "download and unpack an entire bundle", "[-config FILE] [-o DIR] [-restore] SEQ", cmdFetchBundle},
		{"verify", "stream a bundle and check every file against its manifest", "[-config FILE] SEQ", cmdVerify},
		{"keys", "print the encryption keys needed to open bundles", "[-config FILE] [SEQ]", cmdKeys},
	}
}

func main() {
	log.SetFlags(log.Ltime)
	flag.Usage = usage

	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	name := os.Args[1]
	if name == "-h" || name == "--help" || name == "help" {
		usage()
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	for _, c := range commands {
		if c.name == name {
			if err := c.run(ctx, os.Args[2:]); err != nil {
				if errors.Is(err, context.Canceled) {
					fmt.Fprintln(os.Stderr, "interrupted")
					os.Exit(130)
				}
				fmt.Fprintf(os.Stderr, "arkiv %s: %v\n", name, err)
				os.Exit(1)
			}
			return
		}
	}
	fmt.Fprintf(os.Stderr, "arkiv: unknown command %q\n\n", name)
	usage()
	os.Exit(2)
}

func usage() {
	fmt.Fprint(os.Stderr, `arkiv - append-only file catalog and encrypted bundle archiver

Usage:
  arkiv <command> [flags]

Commands:
`)
	for _, c := range commands {
		fmt.Fprintf(os.Stderr, "  %-13s %s\n", c.name, c.summary)
	}
	fmt.Fprint(os.Stderr, `
Run "arkiv <command> -h" for the flags of a single command.

Typical first run:
  arkiv init                 # write arkiv.yaml, then edit source.roots
  arkiv scan                 # build the catalog
  arkiv plan                 # see how bundles would be formed
  arkiv archive              # scan, pack and upload

Getting a file back:
  arkiv find holiday         # which bundle holds it
  arkiv fetch holiday -o ./out
`)
}
