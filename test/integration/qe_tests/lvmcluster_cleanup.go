package qe_tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	o "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// deleteLVMClusterSafely gives the operator time to tear down the on-disk VGs
// before falling back to finalizer removal in test cleanup.
func deleteLVMClusterSafely(name, namespace string) {
	o.Expect(cleanupLVMCluster(runCleanupOC, name, namespace, 3*time.Minute)).To(o.Succeed())
}

type cleanupOC func(context.Context, ...string) ([]byte, error)

func cleanupLVMCluster(run cleanupOC, name, namespace string, gracePeriod time.Duration) error {
	resource := "lvmcluster/" + name
	requestCtx, cancelRequest := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelRequest()
	original, err := readCleanupResource(requestCtx, run, namespace, resource)
	if err != nil || original == nil {
		return err
	}
	if _, err := run(requestCtx, "delete", "-n", namespace, "--ignore-not-found", "--wait=false", resource); err != nil {
		return err
	}
	cancelRequest()

	graceCtx, cancelGrace := context.WithTimeout(context.Background(), gracePeriod)
	err = waitForCleanupDeletion(graceCtx, run, namespace, []string{resource})
	graceErr := graceCtx.Err()
	cancelGrace()
	if err == nil || !errors.Is(graceErr, context.DeadlineExceeded) {
		return err
	}

	forceCtx, cancelForce := context.WithTimeout(context.Background(), ResourceDeleteTimeout)
	defer cancelForce()
	cluster, err := readCleanupResource(forceCtx, run, namespace, resource)
	if err != nil || cluster == nil {
		return err
	}
	if cluster.UID != original.UID || cluster.DeletionTimestamp.IsZero() {
		return fmt.Errorf("refusing to strip finalizers from %s: original object is not terminating: %w", resource, graceErr)
	}

	logf("%s still terminating after %s; stripping finalizers as fallback", resource, gracePeriod)
	output, err := run(forceCtx, "get", "lvmvolumegroup,lvmvolumegroupnodestatus", "-n", namespace, "-o", "json")
	if err != nil {
		return err
	}
	var related metav1.PartialObjectMetadataList
	if err := json.Unmarshal(output, &related); err != nil {
		return fmt.Errorf("reading resources owned by %s: %w", resource, err)
	}

	resources := []string{resource}
	for i := range related.Items {
		item := &related.Items[i]
		owner := metav1.GetControllerOfNoCopy(item)
		if owner == nil || owner.UID != cluster.UID {
			continue
		}
		ref := strings.ToLower(item.Kind) + "/" + item.Name
		if err := clearCleanupFinalizers(forceCtx, run, namespace, ref, item); err != nil {
			return err
		}
		resources = append(resources, ref)
	}
	if err := clearCleanupFinalizers(forceCtx, run, namespace, resource, cluster); err != nil {
		return err
	}

	return waitForCleanupDeletion(forceCtx, run, namespace, resources)
}

func readCleanupResource(ctx context.Context, run cleanupOC, namespace, resource string) (*metav1.PartialObjectMetadata, error) {
	output, err := run(ctx, "get", "-n", namespace, "--ignore-not-found", "-o", "json", resource)
	if err != nil || len(output) == 0 {
		return nil, err
	}
	var obj metav1.PartialObjectMetadata
	if err := json.Unmarshal(output, &obj); err != nil {
		return nil, fmt.Errorf("reading %s: %w", resource, err)
	}
	return &obj, nil
}

func clearCleanupFinalizers(ctx context.Context, run cleanupOC, namespace, resource string, obj *metav1.PartialObjectMetadata) error {
	if len(obj.Finalizers) == 0 {
		return nil
	}
	// The test may reuse the name. Never patch a replacement object.
	patch := fmt.Sprintf(`[{"op":"test","path":"/metadata/uid","value":%q},{"op":"add","path":"/metadata/finalizers","value":[]}]`, obj.UID)
	if _, err := run(ctx, "patch", "-n", namespace, "--type=json", "-p", patch, resource); err != nil {
		current, checkErr := readCleanupResource(ctx, run, namespace, resource)
		if checkErr == nil && (current == nil || current.UID != obj.UID) {
			return nil
		}
		return errors.Join(err, checkErr)
	}
	return nil
}

func waitForCleanupDeletion(ctx context.Context, run cleanupOC, namespace string, resources []string) error {
	// Let the process deadline expire first, so a CLI error before the deadline
	// is distinguishable from exhausting the grace period.
	args := append([]string{"wait", "-n", namespace, "--for=delete", "--timeout=10m"}, resources...)
	_, err := run(ctx, args...)
	return err
}

func runCleanupOC(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "oc", args...)
	output, err := cmd.Output()
	if err != nil {
		commandErr := errors.Join(ctx.Err(), err)
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) != 0 {
			return nil, fmt.Errorf("%s: %w: %s", cmd, commandErr, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("%s: %w", cmd, commandErr)
	}
	return output, nil
}
