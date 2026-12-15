package qe_tests

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCleanupLVMCluster(t *testing.T) {
	const (
		cluster     = "lvmcluster/test"
		vg          = "lvmvolumegroup/vg1"
		otherVG     = "lvmvolumegroup/vg2"
		nodeStatus  = "lvmvolumegroupnodestatus/worker"
		original    = `{"metadata":{"uid":"original","finalizers":["lvms"]}}`
		terminating = `{"metadata":{"uid":"original","finalizers":["lvms"],"deletionTimestamp":"2026-10-20T00:00:00Z"}}`
		replacement = `{"metadata":{"uid":"replacement","finalizers":["lvms"],"deletionTimestamp":"2026-10-20T00:00:00Z"}}`
		related     = `{"items":[
			{"kind":"LVMVolumeGroup","metadata":{"uid":"vg1","name":"vg1","finalizers":["lvms"],"ownerReferences":[{"uid":"original","controller":true}]}},
			{"kind":"LVMVolumeGroup","metadata":{"uid":"vg2","name":"vg2","ownerReferences":[{"uid":"original","controller":true}]}},
			{"kind":"LVMVolumeGroupNodeStatus","metadata":{"uid":"worker","name":"worker","finalizers":["lvms"],"ownerReferences":[{"uid":"original","controller":true}]}},
			{"kind":"LVMVolumeGroupNodeStatus","metadata":{"uid":"unrelated","name":"unrelated","finalizers":["lvms"],"ownerReferences":[{"uid":"different","controller":true}]}}
		]}`
	)
	apiErr := errors.New("API denied request")
	for _, tt := range []struct {
		name              string
		missingAtStart    bool
		initialReadError  bool
		deleteError       bool
		graceWaitError    bool
		graceExpired      bool
		fallbackReadError bool
		remaining         string
		patchError        string
		disappearsOnPatch bool
		verifyError       bool
		wantAPIError      bool
		wantRefusal       bool
		wantPatches       []string
	}{
		{name: "already absent", missingAtStart: true},
		{name: "initial lookup fails", initialReadError: true, wantAPIError: true},
		{name: "graceful deletion completes"},
		{name: "delete rejected", deleteError: true, wantAPIError: true},
		{name: "wait fails before timeout", graceWaitError: true, wantAPIError: true},
		{name: "deletion completed at timeout", graceExpired: true},
		{name: "post-timeout lookup fails", graceExpired: true, fallbackReadError: true, wantAPIError: true},
		{name: "deletion never started", graceExpired: true, remaining: original, wantRefusal: true},
		{name: "name was reused", graceExpired: true, remaining: replacement, wantRefusal: true},
		{name: "stuck deletion clears only owned finalizers", graceExpired: true, remaining: terminating, wantPatches: []string{vg, nodeStatus, cluster}},
		{name: "volume group patch is rejected", graceExpired: true, remaining: terminating, patchError: vg, wantAPIError: true, wantPatches: []string{vg}},
		{name: "node status patch is rejected", graceExpired: true, remaining: terminating, patchError: nodeStatus, wantAPIError: true, wantPatches: []string{vg, nodeStatus}},
		{name: "volume group disappears during fallback", graceExpired: true, remaining: terminating, patchError: vg, disappearsOnPatch: true, wantPatches: []string{vg, nodeStatus, cluster}},
		{name: "related resource removal fails verification", graceExpired: true, remaining: terminating, verifyError: true, wantAPIError: true, wantPatches: []string{vg, nodeStatus, cluster}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var patches []string
			var clusterReads int
			gracePeriod := 3 * time.Second
			if tt.graceExpired {
				gracePeriod = 0
			}
			run := func(ctx context.Context, args ...string) ([]byte, error) {
				ref := args[len(args)-1]
				switch args[0] {
				case "get":
					switch {
					case args[1] == "lvmvolumegroup,lvmvolumegroupnodestatus":
						return []byte(related), nil
					case ref == cluster:
						clusterReads++
						if clusterReads == 1 {
							switch {
							case tt.initialReadError:
								return nil, apiErr
							case tt.missingAtStart:
								return nil, nil
							default:
								return []byte(original), nil
							}
						}
						if tt.fallbackReadError {
							return nil, apiErr
						}
						return []byte(tt.remaining), nil
					case ref == tt.patchError:
						if tt.disappearsOnPatch {
							return nil, nil
						}
						return []byte(`{"metadata":{"uid":"` + strings.SplitN(ref, "/", 2)[1] + `"}}`), nil
					}
				case "delete":
					if tt.missingAtStart || tt.initialReadError {
						t.Fatal("issued delete without finding the target")
					}
					if tt.deleteError {
						return nil, apiErr
					}
					return nil, nil
				case "wait":
					if len(patches) == 0 {
						if tt.graceWaitError {
							return nil, apiErr
						}
						return nil, ctx.Err()
					}
					for _, resource := range []string{cluster, vg, otherVG, nodeStatus} {
						if !slices.Contains(args, resource) {
							t.Errorf("deletion not verified for %s", resource)
						}
					}
					if tt.verifyError {
						return nil, apiErr
					}
					return nil, nil
				case "patch":
					patches = append(patches, ref)
					if ref == tt.patchError {
						return nil, apiErr
					}
					return nil, nil
				}
				t.Fatalf("unexpected oc arguments: %v", args)
				return nil, nil
			}

			err := cleanupLVMCluster(run, "test", "test-ns", gracePeriod)
			switch {
			case tt.wantRefusal:
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "refusing to strip finalizers") {
					t.Fatalf("expected fallback refusal, got %v", err)
				}
			case tt.wantAPIError:
				if !errors.Is(err, apiErr) {
					t.Fatalf("expected API error, got %v", err)
				}
			case err != nil:
				t.Fatalf("cleanup failed: %v", err)
			}
			if !slices.Equal(patches, tt.wantPatches) {
				t.Errorf("patched %v, want %v", patches, tt.wantPatches)
			}
		})
	}
}

func TestCleanupOCCancelsStalledProcess(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "oc"), []byte("#!/bin/sh\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := runCleanupOC(ctx, "delete"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected process deadline error, got %v", err)
	}
}
