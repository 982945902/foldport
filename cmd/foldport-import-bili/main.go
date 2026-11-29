package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"foldport/internal/archive"
	"foldport/internal/biliimport"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	source := flag.String("source", "", "path to the existing Bili index.db (read-only)")
	state := flag.String("state", ".state", "Foldport gateway state directory containing sessions/ and groups/")
	conversation := flag.String("conversation", "", "OMP conversation ID used as the Foldport session ID")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), `Usage: foldport-import-bili --source PATH --state DIR --conversation ID

Import one OMP conversation into its bound Foldport archive as permanent entries.
First send a gateway request to an archive route with X-Foldport-Session: ID.
To select the group on that first request, also set X-Foldport-Storage-Group.
Use the same state directory and conversation ID here. Repeat the command to
pick up new or revised Bili refs. A destination conflict rolls back the import.
A successful import prints JSON counts.`)
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 0 || *source == "" || *conversation == "" {
		flag.Usage()
		return errors.New("provide --source and --conversation and no positional arguments")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var stats biliimport.Stats
	counts, err := archive.ImportBili(ctx, *state, *source, *conversation, func(yield func(archive.Entry) error) error {
		var err error
		stats, err = biliimport.Read(ctx, *source, *conversation, yield)
		return err
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		Source      biliimport.Stats     `json:"source"`
		Destination archive.ImportCounts `json:"destination"`
	}{stats, counts})
}
