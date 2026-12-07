// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/typeurl/v2"
	"google.golang.org/protobuf/types/known/anypb"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type fakeContainerStatusService struct {
	response *runtimeapi.ContainerStatusResponse
	err      error
	verbose  bool
}

func (f *fakeContainerStatusService) ContainerStatus(_ context.Context, _ string, verbose bool) (*runtimeapi.ContainerStatusResponse, error) {
	f.verbose = verbose
	return f.response, f.err
}

func TestResolveContainerImageID(t *testing.T) {
	tests := []struct {
		name      string
		service   *fakeContainerStatusService
		want      string
		wantError string
	}{
		{
			name: "returns the runtime image ID",
			service: &fakeContainerStatusService{response: &runtimeapi.ContainerStatusResponse{
				Status: &runtimeapi.ContainerStatus{ImageId: " sha256:config "},
			}},
			want: "sha256:config",
		},
		{
			name:      "rejects a missing status",
			service:   &fakeContainerStatusService{response: &runtimeapi.ContainerStatusResponse{}},
			wantError: "is missing",
		},
		{
			name: "accepts an unavailable runtime image ID",
			service: &fakeContainerStatusService{response: &runtimeapi.ContainerStatusResponse{
				Status: &runtimeapi.ContainerStatus{},
			}},
		},
		{
			name:      "reports the runtime error",
			service:   &fakeContainerStatusService{err: errors.New("unavailable")},
			wantError: "unavailable",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveContainerImageID(context.Background(), tc.service, "container-id")
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want containing %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveContainerImageID: %v", err)
			}
			if got != tc.want {
				t.Fatalf("image ID = %q, want %q", got, tc.want)
			}
			if tc.service.verbose {
				t.Fatal("ContainerStatus requested verbose output")
			}
		})
	}
}

func TestContainerdConfigDigest(t *testing.T) {
	const cid = "test-container"
	id := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, version, container, ref, want string
	}{
		{"config", "v1", cid, id, id},
		{"unknown schema", "v2", cid, id, ""},
		{"another container", "v1", "other", id, ""},
		{"repository digest", "v1", cid, "repo@" + id, ""},
		{"tag", "v1", cid, "repo:latest", ""},
		{"missing", "v1", cid, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf(`{"Version":%q,"Metadata":{"ID":%q,"ImageRef":%q}}`, tc.version, tc.container, tc.ref)
			got, err := containerdConfigDigest(cid, []byte(data))
			if err != nil || got != tc.want {
				t.Fatalf("config digest = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	if _, err := containerdConfigDigest(cid, []byte("{")); err == nil {
		t.Fatal("invalid container metadata decoded successfully")
	}
}

type imageRecordStore struct {
	containers.Store
	get func(context.Context, string) (containers.Container, error)
}

func (s imageRecordStore) Get(ctx context.Context, id string) (containers.Container, error) {
	return s.get(ctx, id)
}

func TestContainerdResolvesImageSelectedAtCreation(t *testing.T) {
	cri, container := newRecordingRuntimeService()
	config := "sha256:" + strings.Repeat("b", 64)
	container.ImageRef = "repo@sha256:" + strings.Repeat("c", 64)
	lookups := 0
	client, err := containerd.New("", containerd.WithServices(containerd.WithContainerStore(imageRecordStore{
		get: func(ctx context.Context, id string) (containers.Container, error) {
			if ns, _ := namespaces.Namespace(ctx); ns != k8sNamespace || id != container.Id {
				t.Fatalf("lookup in namespace %q for %q", ns, id)
			}
			lookups++
			return containers.Container{Image: container.ImageRef, Extensions: map[string]typeurl.Any{
				"io.cri-containerd.container.metadata": &anypb.Any{
					TypeUrl: "github.com/containerd/cri/pkg/store/container/Metadata",
					Value:   []byte(fmt.Sprintf(`{"Version":"v1","Metadata":{"ID":%q,"ImageRef":%q}}`, id, config)),
				},
			}}, nil
		},
	})))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	rt := ContainerdRuntime{client: client, cri: cri}
	got, err := rt.ResolveContainerImageID(t.Context(), container.Id)
	if err != nil || got != config {
		t.Fatalf("image ID = %q, %v; want stored config %q", got, err, config)
	}
	container.ImageId = "sha256:" + strings.Repeat("a", 64)
	got, err = rt.ResolveContainerImageID(t.Context(), container.Id)
	if err != nil || got != container.ImageId || lookups != 1 {
		t.Fatalf("image ID = %q, %v, metadata lookups = %d; want CRI image ID and one lookup", got, err, lookups)
	}
}
