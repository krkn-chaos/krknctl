package cmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/krkn-chaos/krknctl/pkg/backup"
	"github.com/krkn-chaos/krknctl/pkg/backupstore"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
)

func TestOperatorBackupCommand(t *testing.T) {
	cmd := NewOperatorBackupCommand()

	assert.Equal(t, "backup <namespace>", cmd.Use)
	assert.Contains(t, cmd.Long, "Cloud credentials")

	cmd.SetArgs([]string{})
	assert.Error(t, cmd.Execute())
}

func TestOperatorBackupCommandSuccess(t *testing.T) {
	originalBuildConfig := buildOperatorRESTConfig
	originalDynamicClient := newOperatorDynamicClient
	t.Cleanup(func() {
		buildOperatorRESTConfig = originalBuildConfig
		newOperatorDynamicClient = originalDynamicClient
	})

	buildOperatorRESTConfig = func(_, _ string) (*rest.Config, error) {
		return &rest.Config{}, nil
	}
	newOperatorDynamicClient = func(*rest.Config) (dynamic.Interface, error) {
		return newCommandTestDynamicClient(&unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "krkn.krkn-chaos.dev/v1alpha1",
			"kind":       "KrknUser",
			"metadata": map[string]interface{}{
				"name": "test-user", "namespace": "test-ns",
			},
		}}), nil
	}

	outputDir := t.TempDir()
	cmd := NewOperatorBackupCommand()
	cmd.Flags().String("output", outputDir, "directory for the test archive")
	cmd.Flags().String("passphrase", "test-passphrase", "passphrase")
	cmd.SetArgs([]string{"test-ns"})

	assert.NoError(t, cmd.Execute())
	archives, err := filepath.Glob(filepath.Join(outputDir, "*.tar.gz.enc"))
	assert.NoError(t, err)
	assert.Len(t, archives, 1)
}

func TestOperatorBackupCommandAllowUnencryptedIgnoresEnvironmentPassphrase(t *testing.T) {
	t.Setenv("KRKNCTL_BACKUP_PASSPHRASE", "environment-passphrase")
	originalBuildConfig := buildOperatorRESTConfig
	originalDynamicClient := newOperatorDynamicClient
	t.Cleanup(func() {
		buildOperatorRESTConfig = originalBuildConfig
		newOperatorDynamicClient = originalDynamicClient
	})

	buildOperatorRESTConfig = func(_, _ string) (*rest.Config, error) {
		return &rest.Config{}, nil
	}
	newOperatorDynamicClient = func(*rest.Config) (dynamic.Interface, error) {
		return newCommandTestDynamicClient(&unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "krkn.krkn-chaos.dev/v1alpha1",
			"kind":       "KrknUser",
			"metadata": map[string]interface{}{
				"name": "test-user", "namespace": "test-ns",
			},
		}}), nil
	}

	outputDir := t.TempDir()
	cmd := NewOperatorBackupCommand()
	cmd.Flags().String("output", outputDir, "directory for the test archive")
	cmd.Flags().Bool("allow-unencrypted", false, "allow plaintext backups")
	cmd.SetArgs([]string{"--allow-unencrypted", "test-ns"})

	assert.NoError(t, cmd.Execute())
	plainArchives, err := filepath.Glob(filepath.Join(outputDir, "*.tar.gz"))
	assert.NoError(t, err)
	assert.Len(t, plainArchives, 1)
	encryptedArchives, err := filepath.Glob(filepath.Join(outputDir, "*.tar.gz.enc"))
	assert.NoError(t, err)
	assert.Empty(t, encryptedArchives)
}

func TestOperatorRestoreCommand(t *testing.T) {
	cmd := NewOperatorRestoreCommand()

	assert.Equal(t, "restore <archive-path-or-url> <namespace>", cmd.Use)
	assert.Contains(t, cmd.Long, "replaces existing operator-managed resources")

	cmd.SetArgs([]string{"backup.tar.gz"})
	assert.Error(t, cmd.Execute())
}

func TestOperatorRestoreCommandSuccess(t *testing.T) {
	t.Setenv("KRKNCTL_BACKUP_PASSPHRASE", "environment-passphrase")
	originalBuildConfig := buildOperatorRESTConfig
	originalDynamicClient := newOperatorDynamicClient
	t.Cleanup(func() {
		buildOperatorRESTConfig = originalBuildConfig
		newOperatorDynamicClient = originalDynamicClient
	})

	buildOperatorRESTConfig = func(_, _ string) (*rest.Config, error) {
		return &rest.Config{}, nil
	}
	dynClient := newCommandTestDynamicClient()
	newOperatorDynamicClient = func(*rest.Config) (dynamic.Interface, error) {
		return dynClient, nil
	}

	cmd := NewOperatorRestoreCommand()
	cmd.Flags().Bool("allow-unencrypted", false, "allow plaintext archives")
	cmd.SetArgs([]string{"--allow-unencrypted", createCommandTestArchive(t), "restore-ns"})

	assert.NoError(t, cmd.Execute())
	secret, err := dynClient.Resource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}).Namespace("restore-ns").Get(
		cmd.Context(), "restored-secret", metav1.GetOptions{},
	)
	assert.NoError(t, err)
	assert.Equal(t, "restored-secret", secret.GetName())
}

func TestResolveOperatorKubeconfigRejectsConflictingFlags(t *testing.T) {
	_, err := resolveOperatorKubeconfig("/tmp/config", true, "test")

	assert.EqualError(t, err, "--kind and --kubeconfig cannot be used together")
}

func TestResolveBackupStoreHTTPUpload(t *testing.T) {
	t.Setenv(backupstore.UploadURLEnv, "https://storage.example.test/backup.tar.gz")
	cmd := &cobra.Command{}
	cmd.Flags().String("upload-url", "", "upload URL")
	cmd.Flags().String("s3-bucket", "", "S3 bucket")

	store, err := resolveBackupStore(context.Background(), cmd)
	if err != nil {
		t.Fatalf("resolveBackupStore() error = %v", err)
	}
	if _, ok := store.(*backupstore.HTTPStore); !ok {
		t.Fatalf("store type = %T, want *backupstore.HTTPStore", store)
	}
}

func TestResolveBackupStoreRejectsHTTPAndS3Together(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.Flags().String("upload-url", "https://storage.example.test/backup.tar.gz", "upload URL")
	cmd.Flags().String("s3-bucket", "backup-bucket", "S3 bucket")

	_, err := resolveBackupStore(context.Background(), cmd)
	if err == nil || !strings.Contains(err.Error(), "cannot be used together") {
		t.Fatalf("resolveBackupStore() error = %v, want conflict", err)
	}
}

func TestResolveS3ConfigPreservesEnvironmentSettingsWhenFlagsOverride(t *testing.T) {
	t.Setenv(backupstore.PrefixEnv, "env/prefix")
	t.Setenv(backupstore.RegionEnv, "env-region")
	t.Setenv(backupstore.EndpointEnv, "https://s3.example.test")
	t.Setenv(backupstore.PathStyleEnv, "true")
	t.Setenv(backupstore.PresignTTLEnv, "30m")
	t.Setenv(backupstore.KMSKeyIDEnv, "env-key")

	cmd := &cobra.Command{}
	cmd.Flags().String("s3-prefix", "", "S3 prefix")
	cmd.Flags().String("s3-region", "", "S3 region")
	cmd.Flags().String("s3-endpoint", "", "S3 endpoint")
	cmd.Flags().String("s3-kms-key-id", "", "S3 KMS key")
	config, err := resolveS3Config("backup-bucket", cmd)
	if err != nil {
		t.Fatalf("resolveS3Config() error = %v", err)
	}
	if config.Prefix != "env/prefix" || config.Region != "env-region" || config.Endpoint != "https://s3.example.test" || config.KMSKeyID != "env-key" {
		t.Fatalf("environment S3 settings were not preserved: %+v", config)
	}
	if !config.ForcePathStyle || config.PresignTTL != 30*time.Minute {
		t.Fatalf("environment-only S3 settings were not preserved: %+v", config)
	}
}

func TestResolveOperatorKubeconfigRejectsPathTraversal(t *testing.T) {
	for _, name := range []string{"../evil", "foo/bar", `foo\bar`, "..", "a.b/c"} {
		_, err := resolveOperatorKubeconfig("", true, name)
		assert.Error(t, err, "expected error for cluster name %q", name)
		assert.Contains(t, err.Error(), "invalid characters", "cluster name %q", name)
	}
}

func TestResolveOperatorKubeconfigRejectsEmpty(t *testing.T) {
	_, err := resolveOperatorKubeconfig("", true, "")
	assert.EqualError(t, err, "cluster name must not be empty")
}

func newCommandTestDynamicClient(objects ...runtime.Object) dynamic.Interface {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknusers"}:                   "KrknUserList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknusergroups"}:              "KrknUserGroupList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krkncategories"}:              "KrknCategoryList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknoperatortargets"}:         "KrknOperatorTargetList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknoperatortargetproviders"}: "KrknOperatorTargetProviderList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknscenarioruns"}:            "KrknScenarioRunList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krkngraphruns"}:               "KrknGraphRunList",
		{Group: "", Version: "v1", Resource: "secrets"}:                                              "SecretList",
		{Group: "", Version: "v1", Resource: "configmaps"}:                                           "ConfigMapList",
	}, objects...)
}

func createCommandTestArchive(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	archivePath := filepath.Join(tmpDir, "restore.tar.gz")
	fileData, err := json.Marshal(map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]interface{}{
				"name": "restored-secret",
				"labels": map[string]interface{}{
					"app.kubernetes.io/component": "authentication",
				},
			},
		}},
	})
	assert.NoError(t, err)

	file, err := os.Create(archivePath)
	assert.NoError(t, err)
	gzipWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzipWriter)
	root := backup.ArchiveDirectoryName + "/"
	assert.NoError(t, tarWriter.WriteHeader(&tar.Header{Name: root, Mode: 0700, Typeflag: tar.TypeDir}))
	name := root + "auth-secrets.json"
	assert.NoError(t, tarWriter.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(fileData))}))
	_, err = io.Copy(tarWriter, bytes.NewReader(fileData))
	assert.NoError(t, err)
	assert.NoError(t, tarWriter.Close())
	assert.NoError(t, gzipWriter.Close())
	assert.NoError(t, file.Close())
	return archivePath
}
