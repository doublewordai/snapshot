// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Command snapshot-image-diff reports whether an image update changes files
// that a captured worker used. It does not modify the snapshot or restore it.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/ai-dynamo/snapshot/agent/internal/imagediff"
)

func main() {
	var opts imagediff.Options
	flag.StringVar(&opts.Snapshot, "snapshot", "", "local snapshot directory containing manifest.yaml and CRIU images")
	flag.StringVar(&opts.Store, "store", "", "local OCI content store containing blobs/sha256")
	flag.StringVar(&opts.TargetStore, "target-store", "", "target OCI store (default: same as -store)")
	flag.StringVar(&opts.Source, "source", "", "source platform manifest digest (sha256:...)")
	flag.StringVar(&opts.Target, "target", "", "updated platform manifest digest (sha256:...)")
	flag.Func("profile", "snapshot phase or legacy startup profile JSON (repeat for each file)", func(name string) error {
		opts.Profiles = append(opts.Profiles, name)
		return nil
	})
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}

	report, err := imagediff.Compare(opts)
	if err == nil {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(report)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
