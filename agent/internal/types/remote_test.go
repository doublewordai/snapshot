// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

// An incomplete binding must not silently turn a provider into a same-cluster
// agent or authorize a namespace that happens to reuse a former name.
func TestRemoteControlPlaneRejectsIncompleteBinding(t *testing.T) {
	valid := RemoteControlPlaneSpec{Kubeconfig: "/config/kubeconfig", VirtualNode: "virtual", OriginClusterID: "origin", ProviderClusterID: "provider", Namespace: "source", ProviderNamespace: "target", ProviderNamespaceUID: "namespace-uid", NamespaceMapNamespace: "tenant", NamespaceMapName: "mapping", NamespaceMapUID: "mapping-uid"}
	require.NoError(t, valid.Validate())
	multiple := valid
	multiple.VirtualNode = ""
	multiple.VirtualNodes = []string{"node-a", "node-b"}
	for name, binding := range map[string]RemoteControlPlaneSpec{"one node": valid, "multiple nodes": multiple} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, binding.Validate())
			fields := reflect.ValueOf(binding)
			for i := 0; i < fields.NumField(); i++ {
				if fields.Field(i).IsZero() {
					continue // the unused alternative to the selected node binding
				}
				t.Run(fields.Type().Field(i).Name, func(t *testing.T) {
					broken := binding
					reflect.ValueOf(&broken).Elem().Field(i).SetZero()
					require.Error(t, broken.Validate())
				})
			}
		})
	}
	valid.Kubeconfig = "relative"
	require.ErrorContains(t, valid.Validate(), "absolute")
}
