// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Command snapshot-image-profile observes a dedicated worker's image
// filesystem across a CRIU checkpoint or restore.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ai-dynamo/snapshot/agent/internal/accessprofile"
	"github.com/ai-dynamo/snapshot/agent/internal/imagediff"
)

func main() {
	var opts imagediff.ObserveOptions
	flag.StringVar(&opts.Root, "root", "", "dedicated worker root with its snapshot control mount")
	flag.StringVar(&opts.Store, "store", "", "local OCI content store containing blobs/sha256")
	flag.StringVar(&opts.Source, "source", "", "original platform manifest digest (sha256:...)")
	flag.StringVar(&opts.Output, "output", "", "new profile file outside the worker root")
	flag.StringVar(&opts.Phase, "phase", "", accessprofile.PreCheckpoint+" or "+accessprofile.PostRestore)
	verified := flag.Bool("verified", false, "signal a verified response to the active post-restore observer (use only with --root)")
	timeout := flag.Duration("timeout", 30*time.Minute, "maximum duration including image verification")
	flag.Parse()
	if flag.NArg() != 0 || *timeout <= 0 || opts.Root == "" || (*verified && flag.NFlag() != 2) {
		flag.Usage()
		os.Exit(2)
	}
	var err error
	if *verified {
		err = accessprofile.Verify(opts.Root)
	} else {
		err = run(opts, *timeout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(opts imagediff.ObserveOptions, timeout time.Duration) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return imagediff.Observe(ctx, opts, func() { fmt.Fprintln(os.Stderr, "armed", opts.Phase) })
}
