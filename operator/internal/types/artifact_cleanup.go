// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package types defines what the operator's packages share: the operator's
// configuration, and the labels of the Secrets and ConfigMaps it writes
// outside Helm.
package types

import (
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	DefaultArtifactScanInterval = 10 * time.Minute
	DefaultArtifactBatchSize    = 10
	DefaultArtifactListAttempts = 3
	DefaultArtifactWorkers      = 5
	DefaultArtifactTaskTimeout  = 10 * time.Minute
	DefaultArtifactBackendType  = "pvc"
)

// ArtifactCleanupConfig configures content finalizer cleanup and orphan scans.
type ArtifactCleanupConfig struct {
	// StoreID identifies the configured backend; empty permits legacy content only.
	StoreID string
	// RemoteAgentNodes lists virtual nodes whose agents clean up their own artifacts.
	RemoteAgentNodes string
	// ClusterID is the UID of the kube-system namespace. Empty disables the
	// `.origin` and `.retained` records.
	ClusterID    string
	BasePath     string
	ScanInterval time.Duration
	BatchSize    int
	ListAttempts int
	Workers      int
	TaskTimeout  time.Duration
	BackendType  string
}

func (c ArtifactCleanupConfig) Validate() error {
	if c.RemoteAgentNodes != "" {
		for _, node := range strings.Split(c.RemoteAgentNodes, ",") {
			if errs := validation.IsDNS1123Subdomain(node); len(errs) != 0 {
				return fmt.Errorf("remote agent node %q: %s", node, strings.Join(errs, "; "))
			}
		}
	}
	if c.ScanInterval <= 0 {
		return fmt.Errorf("artifact scan interval must be positive")
	}
	if c.BatchSize <= 0 || c.ListAttempts <= 0 {
		return fmt.Errorf("artifact cleanup integer limits must be positive")
	}
	if c.Workers <= 0 {
		return fmt.Errorf("artifact cleanup worker count must be positive")
	}
	if c.TaskTimeout <= 0 {
		return fmt.Errorf("artifact cleanup task timeout must be positive")
	}
	if c.BackendType == "" {
		return fmt.Errorf("artifact cleanup backend type is required")
	}
	if strings.EqualFold(c.BackendType, "s3") {
		return nil
	}
	if c.BasePath == "" {
		return fmt.Errorf("snapshot storage base path is required")
	}
	return nil
}
