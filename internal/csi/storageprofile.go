package csi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// ApplyStorageProfiles merges spec into KubeVirt CDI's StorageProfile for each StorageClass.
//
// CDI creates a StorageProfile for every StorageClass and fills in what to ask for (access
// mode, volume mode, clone strategy) only for drivers it knows, which Velocor isn't; without
// one, every DataVolume has to spell those out. CDI owns the object, so it's patched rather
// than created, after waiting for CDI to make it. It runs as a Helm hook on every install and
// upgrade, which also restores a profile that CDI reset because its class was recreated.
func ApplyStorageProfiles(ctx context.Context, logger *slog.Logger, classes []string, spec json.RawMessage) error {
	k, err := inClusterClient()
	if err != nil {
		return err
	}
	return applyStorageProfiles(ctx, logger, k, classes, spec, 3*time.Second)
}

func applyStorageProfiles(ctx context.Context, logger *slog.Logger, k *kubeClient, classes []string, spec json.RawMessage, poll time.Duration) error {
	body, err := json.Marshal(map[string]json.RawMessage{"spec": spec})
	if err != nil {
		return err
	}
	for _, class := range classes {
		path := "/apis/cdi.kubevirt.io/v1beta1/storageprofiles/" + class
		for {
			code, err := k.do(ctx, http.MethodGet, path, "", nil)
			if err == nil && code == http.StatusOK {
				break
			}
			if code != http.StatusNotFound && err == nil {
				return fmt.Errorf("get StorageProfile %s: HTTP %d", class, code)
			}
			logger.Info("waiting for CDI to create the StorageProfile", "storage_class", class)
			select {
			case <-ctx.Done():
				return fmt.Errorf("StorageProfile %s never appeared (is CDI installed, and does the StorageClass exist?): %w", class, ctx.Err())
			case <-time.After(poll):
			}
		}
		if code, err := k.do(ctx, http.MethodPatch, path, "application/merge-patch+json", body); err != nil || code != http.StatusOK {
			return fmt.Errorf("patch StorageProfile %s: HTTP %d %v", class, code, err)
		}
		logger.Info("StorageProfile applied", "storage_class", class, "spec", string(spec))
	}
	return nil
}
