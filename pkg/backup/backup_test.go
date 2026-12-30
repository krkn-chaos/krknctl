package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func newFakeDynamicClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknusers"}:                   "KrknUserList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknusergroups"}:              "KrknUserGroupList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krkncategories"}:              "KrknCategoryList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknoperatortargets"}:         "KrknOperatorTargetList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknoperatortargetproviders"}: "KrknOperatorTargetProviderList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknscenarioruns"}:            "KrknScenarioRunList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krkngraphruns"}:               "KrknGraphRunList",
		{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknfiletypes"}:               "KrknFileTypeList",
		{Group: "", Version: "v1", Resource: "secrets"}:                                              "SecretList",
		{Group: "", Version: "v1", Resource: "configmaps"}:                                           "ConfigMapList",
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind, objects...)
}

func createTarGz(archivePath, sourceParent, rootName string) (retErr error) {
	archiveRoot, err := os.OpenRoot(filepath.Dir(archivePath))
	if err != nil {
		return err
	}
	defer archiveRoot.Close()

	file, err := archiveRoot.OpenFile(filepath.Base(archivePath), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := file.Close(); retErr == nil && closeErr != nil {
			retErr = closeErr
		}
	}()
	return createTarGzFile(file, sourceParent, rootName)
}

func makeUnstructured(apiVersion, kind, name, namespace string, extra map[string]interface{}) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata": map[string]interface{}{
				"name":              name,
				"namespace":         namespace,
				"resourceVersion":   "12345",
				"uid":               "abc-123",
				"creationTimestamp": "2026-01-01T00:00:00Z",
				"generation":        int64(1),
				"managedFields":     []interface{}{},
				"annotations": map[string]interface{}{
					"kubectl.kubernetes.io/last-applied-configuration": "{}",
					"keep-this": "yes",
				},
			},
		},
	}
	for k, v := range extra {
		obj.Object[k] = v
	}
	return obj
}

func TestStripMetadata(t *testing.T) {
	obj := makeUnstructured("v1", "Secret", "test", "ns", nil)
	meta := obj.Object["metadata"].(map[string]interface{})
	meta["ownerReferences"] = []interface{}{map[string]interface{}{"name": "source-owner", "uid": "source-uid"}}
	StripMetadata(obj.Object)

	meta = obj.Object["metadata"].(map[string]interface{})
	assert.Nil(t, meta["resourceVersion"])
	assert.Nil(t, meta["uid"])
	assert.Nil(t, meta["creationTimestamp"])
	assert.Nil(t, meta["generation"])
	assert.Nil(t, meta["managedFields"])
	assert.Nil(t, meta["ownerReferences"])
	assert.Equal(t, "ns", meta["namespace"])

	annotations := meta["annotations"].(map[string]interface{})
	assert.Nil(t, annotations["kubectl.kubernetes.io/last-applied-configuration"])
	assert.Equal(t, "yes", annotations["keep-this"])
}

func TestStripMetadata_EmptyAnnotations(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]interface{}{
				"name": "test",
				"annotations": map[string]interface{}{
					"kubectl.kubernetes.io/last-applied-configuration": "{}",
				},
			},
		},
	}
	StripMetadata(obj.Object)
	meta := obj.Object["metadata"].(map[string]interface{})
	assert.Nil(t, meta["annotations"])
}

func TestStripMetadataPreservesKrknUserActiveStatus(t *testing.T) {
	obj := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknUser", "user", "ns", map[string]interface{}{
		"status": map[string]interface{}{
			"active":  true,
			"created": "2026-01-01T00:00:00Z",
		},
	})
	StripMetadata(obj.Object)

	status, found, err := unstructured.NestedMap(obj.Object, "status")
	assert.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, true, status["active"])
	assert.NotContains(t, status, "created")
}

func TestBuildListJSON(t *testing.T) {
	list := &unstructured.UnstructuredList{
		Items: []unstructured.Unstructured{
			*makeUnstructured("v1", "Secret", "s1", "ns", map[string]interface{}{
				"status": map[string]interface{}{"ready": true},
			}),
		},
	}

	data, err := buildListJSON(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, list)
	assert.Nil(t, err)

	var result map[string]interface{}
	assert.Nil(t, json.Unmarshal(data, &result))
	assert.Equal(t, "v1", result["apiVersion"])
	assert.Equal(t, "List", result["kind"])

	items := result["items"].([]interface{})
	assert.Equal(t, 1, len(items))

	item := items[0].(map[string]interface{})
	meta := item["metadata"].(map[string]interface{})
	assert.Nil(t, meta["resourceVersion"])
	assert.Nil(t, meta["uid"])
	assert.Nil(t, item["status"])
}

func TestCreateBackup_RejectsEmptyNamespace(t *testing.T) {
	_, err := CreateBackup(context.Background(), newFakeDynamicClient(), BackupConfig{})
	assert.EqualError(t, err, "namespace must not be empty")
}

func TestCreateBackupRequiresPassphraseUnlessExplicitOptOut(t *testing.T) {
	user := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknUser", "testuser", "test-ns", nil)
	outputDir := t.TempDir()

	archivePath, err := CreateBackup(context.Background(), newFakeDynamicClient(user), BackupConfig{
		Namespace: "test-ns",
		OutputDir: outputDir,
	})
	assert.ErrorContains(t, err, "backup encryption passphrase is required")
	assert.Empty(t, archivePath)

	archivePath, err = CreateBackup(context.Background(), newFakeDynamicClient(user), BackupConfig{
		Namespace:        "test-ns",
		OutputDir:        outputDir,
		AllowUnencrypted: true,
	})
	assert.NoError(t, err)
	assert.NotEmpty(t, archivePath)
}

func TestCreateBackupRejectsWhitespacePassphraseEvenWithOptOut(t *testing.T) {
	user := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknUser", "testuser", "test-ns", nil)
	_, err := CreateBackup(context.Background(), newFakeDynamicClient(user), BackupConfig{
		Namespace:        "test-ns",
		OutputDir:        t.TempDir(),
		Passphrase:       "   ",
		AllowUnencrypted: true,
	})
	assert.ErrorContains(t, err, "invalid backup passphrase")
}

func TestBackup_CreatesArchive(t *testing.T) {
	user := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknUser", "testuser", "test-ns", nil)
	dynClient := newFakeDynamicClient(user)

	outputDir := t.TempDir()
	archivePath, err := CreateBackup(context.Background(), dynClient, BackupConfig{
		Namespace:        "test-ns",
		OutputDir:        outputDir,
		AllowUnencrypted: true,
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, archivePath)

	_, statErr := os.Stat(archivePath)
	assert.Nil(t, statErr)

	files := listTarGzFiles(t, archivePath)
	assert.True(t, containsArchivePath(files, "krknuser.json"))
	assert.False(t, containsArchivePath(files, "krkn-operator-jwt"))
}

func TestEncryptedBackupRoundTrip(t *testing.T) {
	user := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknUser", "testuser", "test-ns", nil)
	outputDir := t.TempDir()

	archivePath, err := CreateBackup(context.Background(), newFakeDynamicClient(user), BackupConfig{
		Namespace:  "test-ns",
		OutputDir:  outputDir,
		BackupName: "encrypted-backup",
		Passphrase: "test-passphrase",
	})
	assert.NoError(t, err)
	assert.Equal(t, filepath.Join(outputDir, "encrypted-backup.tar.gz.enc"), archivePath)
	assert.True(t, IsEncryptedArchive(archivePath))
	assert.NoFileExists(t, filepath.Join(outputDir, "encrypted-backup.tar.gz"))

	dynClient := newFakeDynamicClient()
	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:  "restore-ns",
		BackupPath: archivePath,
		Passphrase: "test-passphrase",
	}))

	_, err = dynClient.Resource(schema.GroupVersionResource{
		Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknusers",
	}).Namespace("restore-ns").Get(context.Background(), "testuser", metav1.GetOptions{})
	assert.NoError(t, err)
}

func TestBackupAndRestoreCategories(t *testing.T) {
	const namespace = "test-ns"
	category := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknCategory", "database", namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name": "database", "namespace": namespace,
			"labels": map[string]interface{}{
				"categories.krkn.krkn-chaos.dev/available-to-all": "true",
			},
			"annotations": map[string]interface{}{
				"categories.krkn.krkn-chaos.dev/created-by": "user-1",
			},
		},
		"spec": map[string]interface{}{"color": "#FF5733"},
	})

	archivePath, err := CreateBackup(context.Background(), newFakeDynamicClient(category), BackupConfig{
		Namespace:        namespace,
		OutputDir:        t.TempDir(),
		AllowUnencrypted: true,
	})
	assert.NoError(t, err)
	items := readArchiveList(t, archivePath, "krkncategory.json")
	assert.Len(t, items, 1)

	dynClient := newFakeDynamicClient()
	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	}))

	restored, err := dynClient.Resource(schema.GroupVersionResource{
		Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krkncategories",
	}).Namespace("restore-ns").Get(context.Background(), "database", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, "#FF5733", restored.Object["spec"].(map[string]interface{})["color"])
	assert.Equal(t, "true", restored.GetLabels()["categories.krkn.krkn-chaos.dev/available-to-all"])
	assert.Equal(t, "user-1", restored.GetAnnotations()["categories.krkn.krkn-chaos.dev/created-by"])
}

func TestBackupIncludesCloudCredentialsAndWorkflows(t *testing.T) {
	namespace := "test-ns"
	cloudCredentials := makeUnstructured("v1", "Secret", "aws-creds", namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name": "aws-creds", "namespace": namespace,
			"labels": map[string]interface{}{
				"app.kubernetes.io/name": "krkn-operator", "app.kubernetes.io/component": "cloud-credential",
			},
		},
		"data": map[string]interface{}{"access-key": "test-secret"},
	})
	workflow := makeUnstructured("v1", "ConfigMap", "workflow-one", namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name": "workflow-one", "namespace": namespace,
			"labels": map[string]interface{}{
				"files.krkn.krkn-chaos.dev/file-purpose": "workflow-template",
				"files.krkn.krkn-chaos.dev/file-id":      "file-001",
			},
			"annotations": map[string]interface{}{
				"files.krkn.krkn-chaos.dev/workflow-name": "my-workflow",
			},
		},
		"data": map[string]interface{}{"workflow.json": "{\"nodes\": []}"},
	})
	report := makeUnstructured("v1", "ConfigMap", "krkn-report-run-one", namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name": "krkn-report-run-one", "namespace": namespace,
			"labels": map[string]interface{}{
				"app": "krkn-operator", "component": "reports", "krkn-scenario-run": "run-one",
			},
		},
		"data":       map[string]interface{}{"summary.html": "<html>report</html>"},
		"binaryData": map[string]interface{}{"summary.pdf": "cGRm"},
	})
	archivePath, err := CreateBackup(context.Background(), newFakeDynamicClient(cloudCredentials, workflow, report), BackupConfig{
		Namespace: namespace, OutputDir: t.TempDir(), AllowUnencrypted: true,
	})
	assert.NoError(t, err)
	files := listTarGzFiles(t, archivePath)
	assert.True(t, containsArchivePath(files, "cloud-credential-secrets.json"))
	assert.True(t, containsArchivePath(files, "workflow-configmaps.json"))
	assert.True(t, containsArchivePath(files, "report-configmaps.json"))
}

func TestBackupAndRestoreOIDCProviderAndBlockSecrets(t *testing.T) {
	const namespace = "test-ns"
	provider := makeUnstructured("v1", "Secret", "krkn-identity-provider-corp", namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name": "krkn-identity-provider-corp", "namespace": namespace,
			"labels": map[string]interface{}{
				"krkn.krkn-chaos.dev/identity-provider": "true",
				"app.kubernetes.io/name":                "krkn-operator",
			},
		},
		"data": map[string]interface{}{"clientSecret": "dGVzdC1vbmx5LXNlY3JldA=="},
	})
	block := makeUnstructured("v1", "Secret", "krkn-oidc-block-abc", namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name": "krkn-oidc-block-abc", "namespace": namespace,
			"labels": map[string]interface{}{
				"krkn.krkn-chaos.dev/oidc-block": "true",
				"app.kubernetes.io/name":         "krkn-operator",
			},
		},
		"data": map[string]interface{}{"subject": "YmxvY2tlZC1zdWJqZWN0"},
	})

	archivePath, err := CreateBackup(context.Background(), newFakeDynamicClient(provider, block), BackupConfig{
		Namespace: namespace, OutputDir: t.TempDir(), BackupName: "oidc-settings", AllowUnencrypted: true,
	})
	assert.NoError(t, err)
	files := listTarGzFiles(t, archivePath)
	assert.True(t, containsArchivePath(files, "identity-provider-secrets.json"))
	assert.True(t, containsArchivePath(files, "oidc-block-secrets.json"))

	dynClient := newFakeDynamicClient()
	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	}))

	secretGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	restored, err := dynClient.Resource(secretGVR).Namespace("restore-ns").Get(context.Background(), "krkn-identity-provider-corp", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, "dGVzdC1vbmx5LXNlY3JldA==", restored.Object["data"].(map[string]interface{})["clientSecret"])

	restored, err = dynClient.Resource(secretGVR).Namespace("restore-ns").Get(context.Background(), "krkn-oidc-block-abc", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, "YmxvY2tlZC1zdWJqZWN0", restored.Object["data"].(map[string]interface{})["subject"])
}

func TestBackupIncludesOnlyCompletedRunHistory(t *testing.T) {
	const namespace = "test-ns"
	succeededScenario := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknScenarioRun", "scenario-succeeded", namespace, map[string]interface{}{
		"status": map[string]interface{}{
			"phase":            "Succeeded",
			"clusterJobs":      []interface{}{map[string]interface{}{"phase": "Succeeded"}},
			"resiliencyScores": []interface{}{map[string]interface{}{"calculated": float64(91.5)}},
		},
	})
	runningScenario := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknScenarioRun", "scenario-running", namespace, map[string]interface{}{
		"status": map[string]interface{}{"phase": "Running"},
	})
	completedGraph := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknGraphRun", "graph-completed", namespace, map[string]interface{}{
		"status": map[string]interface{}{
			"phase":            "Completed",
			"startTime":        "2026-10-16T12:00:00Z",
			"completionTime":   "2026-10-16T12:30:00Z",
			"nodeStatuses":     []interface{}{map[string]interface{}{"nodeId": "node-a", "phase": "Completed"}},
			"resiliencyScores": []interface{}{map[string]interface{}{"calculated": float64(88.0)}},
		},
	})
	runningGraph := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknGraphRun", "graph-running", namespace, map[string]interface{}{
		"status": map[string]interface{}{"phase": "Running"},
	})

	archivePath, err := CreateBackup(context.Background(), newFakeDynamicClient(
		succeededScenario, runningScenario, completedGraph, runningGraph,
	), BackupConfig{Namespace: namespace, OutputDir: t.TempDir(), AllowUnencrypted: true})
	assert.NoError(t, err)

	scenarioList := readArchiveList(t, archivePath, "krknscenariorun.json")
	assert.Len(t, scenarioList, 1)
	assert.Equal(t, "scenario-succeeded", scenarioList[0].(map[string]interface{})["metadata"].(map[string]interface{})["name"])
	assert.Equal(t, "Succeeded", scenarioList[0].(map[string]interface{})["status"].(map[string]interface{})["phase"])
	assert.NotNil(t, scenarioList[0].(map[string]interface{})["status"].(map[string]interface{})["resiliencyScores"])

	graphList := readArchiveList(t, archivePath, "krkngraphrun.json")
	assert.Len(t, graphList, 1)
	assert.Equal(t, "graph-completed", graphList[0].(map[string]interface{})["metadata"].(map[string]interface{})["name"])
	assert.Equal(t, "Completed", graphList[0].(map[string]interface{})["status"].(map[string]interface{})["phase"])
	assert.NotNil(t, graphList[0].(map[string]interface{})["status"].(map[string]interface{})["nodeStatuses"])
}

func TestRestoreCompletedRunHistoryPreservesStatus(t *testing.T) {
	const namespace = "test-ns"
	scenario := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknScenarioRun", "scenario-succeeded", namespace, map[string]interface{}{
		"status": map[string]interface{}{
			"phase":            "PartiallyFailed",
			"resiliencyScores": []interface{}{map[string]interface{}{"calculated": float64(72.5)}},
		},
	})
	archivePath, err := CreateBackup(context.Background(), newFakeDynamicClient(scenario), BackupConfig{
		Namespace:        namespace,
		OutputDir:        t.TempDir(),
		AllowUnencrypted: true,
	})
	assert.NoError(t, err)

	dynClient := newFakeDynamicClient()
	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	}))

	resource, err := dynClient.Resource(schema.GroupVersionResource{
		Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknscenarioruns",
	}).Namespace("restore-ns").Get(context.Background(), "scenario-succeeded", metav1.GetOptions{})
	assert.NoError(t, err)
	status, found, err := unstructured.NestedMap(resource.Object, "status")
	assert.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "PartiallyFailed", status["phase"])
	assert.NotNil(t, status["resiliencyScores"])
	assert.Equal(t, "true", resource.GetAnnotations()[HistoryOnlyAnnotation])
}

func TestRestoreCompletedRunHistoryRetriesStatusConflict(t *testing.T) {
	const namespace = "test-ns"
	scenario := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknScenarioRun", "scenario-succeeded", namespace, map[string]interface{}{
		"status": map[string]interface{}{"phase": "Succeeded"},
	})
	archivePath, err := CreateBackup(context.Background(), newFakeDynamicClient(scenario), BackupConfig{
		Namespace:        namespace,
		OutputDir:        t.TempDir(),
		AllowUnencrypted: true,
	})
	assert.NoError(t, err)

	dynClient := newFakeDynamicClient()
	statusUpdates := 0
	dynClient.PrependReactor("update", "krknscenarioruns", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "status" {
			statusUpdates++
			if statusUpdates == 1 {
				return true, nil, apierrors.NewConflict(
					schema.GroupResource{Group: "krkn.krkn-chaos.dev", Resource: "krknscenarioruns"},
					"scenario-succeeded", fmt.Errorf("simulated concurrent update"),
				)
			}
		}
		return false, nil, nil
	})

	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	}))
	assert.GreaterOrEqual(t, statusUpdates, 2)
}

func TestBackupRestoreCancelledRuns(t *testing.T) {
	const namespace = "test-ns"
	cancelledScenario := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknScenarioRun", "scenario-cancelled", namespace, map[string]interface{}{
		"status": map[string]interface{}{"phase": "Cancelled"},
	})
	cancelledGraph := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknGraphRun", "graph-cancelled", namespace, map[string]interface{}{
		"status": map[string]interface{}{"phase": "Cancelled"},
	})
	archivePath, err := CreateBackup(context.Background(), newFakeDynamicClient(cancelledScenario, cancelledGraph), BackupConfig{
		Namespace:        namespace,
		OutputDir:        t.TempDir(),
		AllowUnencrypted: true,
	})
	assert.NoError(t, err)

	dynClient := newFakeDynamicClient()
	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	}))

	scenarioRun, err := dynClient.Resource(schema.GroupVersionResource{
		Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknscenarioruns",
	}).Namespace("restore-ns").Get(context.Background(), "scenario-cancelled", metav1.GetOptions{})
	assert.NoError(t, err)
	phase, _, _ := unstructured.NestedString(scenarioRun.Object, "status", "phase")
	assert.Equal(t, "Cancelled", phase)

	graphRun, err := dynClient.Resource(schema.GroupVersionResource{
		Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krkngraphruns",
	}).Namespace("restore-ns").Get(context.Background(), "graph-cancelled", metav1.GetOptions{})
	assert.NoError(t, err)
	graphPhase, _, _ := unstructured.NestedString(graphRun.Object, "status", "phase")
	assert.Equal(t, "Cancelled", graphPhase)
}

func TestRestoreReportConfigMap(t *testing.T) {
	const namespace = "test-ns"
	report := makeUnstructured("v1", "ConfigMap", "krkn-report-run-one", namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name": "krkn-report-run-one", "namespace": namespace,
			"labels": map[string]interface{}{
				"app": "krkn-operator", "component": "reports", "krkn-scenario-run": "run-one",
			},
			"ownerReferences": []interface{}{map[string]interface{}{"name": "source-run", "uid": "source-uid"}},
		},
		"data":       map[string]interface{}{"summary.html": "<html>report</html>"},
		"binaryData": map[string]interface{}{"summary.pdf": "cGRm"},
	})
	archivePath, err := CreateBackup(context.Background(), newFakeDynamicClient(report), BackupConfig{
		Namespace:        namespace,
		OutputDir:        t.TempDir(),
		AllowUnencrypted: true,
	})
	assert.NoError(t, err)

	dynClient := newFakeDynamicClient()
	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	}))

	restored, err := dynClient.Resource(schema.GroupVersionResource{
		Group: "", Version: "v1", Resource: "configmaps",
	}).Namespace("restore-ns").Get(context.Background(), "krkn-report-run-one", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, "<html>report</html>", restored.Object["data"].(map[string]interface{})["summary.html"])
	assert.Equal(t, "cGRm", restored.Object["binaryData"].(map[string]interface{})["summary.pdf"])
	assert.Empty(t, restored.GetOwnerReferences())
}

func TestBackup_SkipsEmptyResources(t *testing.T) {
	dynClient := newFakeDynamicClient()

	outputDir := t.TempDir()
	_, err := CreateBackup(context.Background(), dynClient, BackupConfig{
		Namespace:        "empty-ns",
		OutputDir:        outputDir,
		AllowUnencrypted: true,
	})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "no resources were backed up")
}

func TestBackup_DoesNotOverwriteExistingArchive(t *testing.T) {
	user := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknUser", "testuser", "test-ns", nil)
	dynClient := newFakeDynamicClient(user)
	outputDir := t.TempDir()
	backupName := "existing.tar.gz"
	existingPath := filepath.Join(outputDir, backupName)
	assert.NoError(t, os.WriteFile(existingPath, []byte("original"), 0600))

	_, err := CreateBackup(context.Background(), dynClient, BackupConfig{
		Namespace:        "test-ns",
		OutputDir:        outputDir,
		BackupName:       backupName,
		AllowUnencrypted: true,
	})
	assert.Error(t, err)
	data, readErr := os.ReadFile(existingPath)
	assert.NoError(t, readErr)
	assert.Equal(t, []byte("original"), data)
}

func TestBackup_EncryptionFailureRemovesPlaintextArchive(t *testing.T) {
	user := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknUser", "testuser", "test-ns", nil)
	dynClient := newFakeDynamicClient(user)
	outputDir := t.TempDir()
	backupName := "backup.tar.gz"
	plainPath := filepath.Join(outputDir, backupName)
	encPath := plainPath + encryptedSuffix

	// EncryptFile uses O_EXCL. Pre-creating the destination deterministically
	// forces encryption to fail after the plaintext archive has been created.
	assert.NoError(t, os.WriteFile(encPath, []byte("existing encrypted backup"), 0600))

	archivePath, err := CreateBackup(context.Background(), dynClient, BackupConfig{
		Namespace:  "test-ns",
		OutputDir:  outputDir,
		BackupName: backupName,
		Passphrase: "secret-passphrase",
	})

	assert.Error(t, err)
	assert.Empty(t, archivePath)
	assert.NoFileExists(t, plainPath)
	assert.FileExists(t, encPath)
}

func TestBackup_EncryptedPlaintextNeverInOutputDir(t *testing.T) {
	user := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknUser", "testuser", "test-ns", nil)
	dynClient := newFakeDynamicClient(user)
	outputDir := t.TempDir()

	archivePath, err := CreateBackup(context.Background(), dynClient, BackupConfig{
		Namespace:  "test-ns",
		OutputDir:  outputDir,
		Passphrase: "test-passphrase",
	})
	assert.NoError(t, err)
	assert.True(t, strings.HasSuffix(archivePath, encryptedSuffix))

	entries, err := os.ReadDir(outputDir)
	assert.NoError(t, err)
	for _, entry := range entries {
		assert.True(t, strings.HasSuffix(entry.Name(), encryptedSuffix),
			"output dir should only contain .enc file, found: %s", entry.Name())
	}
}

func TestRestore_AppliesResources(t *testing.T) {
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{
			map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata": map[string]interface{}{
					"name":   "test-secret",
					"labels": map[string]interface{}{"app.kubernetes.io/component": "authentication"},
				},
				"data": map[string]interface{}{"key": "dmFsdWU="},
			},
		},
	}, "auth-secrets.json")

	dynClient := newFakeDynamicClient()
	err := RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	})
	assert.Nil(t, err)

	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	secret, err := dynClient.Resource(gvr).Namespace("restore-ns").Get(context.Background(), "test-secret", metav1.GetOptions{})
	assert.Nil(t, err)
	assert.Equal(t, "test-secret", secret.GetName())
}

func TestRestoreRejectsUnencryptedArchiveByDefault(t *testing.T) {
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items":      []interface{}{},
	}, "auth-secrets.json")

	err := RestoreBackup(context.Background(), newFakeDynamicClient(), RestoreConfig{
		Namespace:  "restore-ns",
		BackupPath: archivePath,
	})
	assert.ErrorContains(t, err, "unencrypted archives are disabled")
}

func TestRestoreRejectsWhitespacePassphraseEvenWithOptOut(t *testing.T) {
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items":      []interface{}{},
	}, "auth-secrets.json")

	err := RestoreBackup(context.Background(), newFakeDynamicClient(), RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		Passphrase:       "   ",
		AllowUnencrypted: true,
	})
	assert.ErrorContains(t, err, "invalid restore passphrase")
}

func TestRestore_StripsOwnerReferencesAndFinalizers(t *testing.T) {
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{
			map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata": map[string]interface{}{
					"name":   "owned-secret",
					"labels": map[string]interface{}{"app.kubernetes.io/component": "authentication"},
					"ownerReferences": []interface{}{
						map[string]interface{}{
							"apiVersion": "v1", "kind": "Pod",
							"name": "evil-owner", "uid": "fake-uid",
						},
					},
					"finalizers": []interface{}{"evil.io/hold"},
				},
			},
		},
	}, "auth-secrets.json")

	dynClient := newFakeDynamicClient()
	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	}))

	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	secret, err := dynClient.Resource(gvr).Namespace("restore-ns").Get(context.Background(), "owned-secret", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Empty(t, secret.GetOwnerReferences(), "ownerReferences should be stripped during restore")
	assert.Empty(t, secret.GetFinalizers(), "finalizers should be stripped during restore")
}

// restoreOwners backs up the source objects, restores them over the destination
// objects, and returns the owners of the scenario run and its report.
func restoreOwners(t *testing.T, source, destination []runtime.Object) (run, report []metav1.OwnerReference) {
	t.Helper()
	ctx := context.Background()
	archivePath, err := CreateBackup(ctx, newFakeDynamicClient(source...), BackupConfig{Namespace: "test-ns", OutputDir: t.TempDir(), AllowUnencrypted: true})
	assert.NoError(t, err)

	client := newFakeDynamicClient(destination...)
	assert.NoError(t, RestoreBackup(ctx, client, RestoreConfig{Namespace: "test-ns", BackupPath: archivePath, AllowUnencrypted: true}))

	runs := schema.GroupVersionResource{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknscenarioruns"}
	restoredRun, err := client.Resource(runs).Namespace("test-ns").Get(ctx, "run-one", metav1.GetOptions{})
	assert.NoError(t, err)
	reports := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	restoredReport, err := client.Resource(reports).Namespace("test-ns").Get(ctx, "krkn-report-run-one", metav1.GetOptions{})
	assert.NoError(t, err)
	return restoredRun.GetOwnerReferences(), restoredReport.GetOwnerReferences()
}

func TestRestore_LinksRunAndReportToParent(t *testing.T) {
	objects := func(graphUID, runUID types.UID) []runtime.Object {
		status := map[string]interface{}{"status": map[string]interface{}{"phase": "Failed"}}
		graph := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknGraphRun", "graph-one", "test-ns", status)
		graph.SetUID(graphUID)
		run := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknScenarioRun", "run-one", "test-ns", status)
		run.SetUID(runUID)
		run.SetLabels(map[string]string{"krkn.dev/graph-run": "graph-one"})
		report := makeUnstructured("v1", "ConfigMap", "krkn-report-run-one", "test-ns", nil)
		report.SetLabels(map[string]string{"app": "krkn-operator", "component": "reports", "krkn-scenario-run": "run-one"})
		return []runtime.Object{graph, run, report}
	}

	run, report := restoreOwners(t, objects("old-graph", "old-run"), objects("new-graph", "new-run"))

	if assert.Len(t, run, 1) {
		assert.Equal(t, "KrknGraphRun", run[0].Kind)
		assert.Equal(t, types.UID("new-graph"), run[0].UID)
	}
	if assert.Len(t, report, 1) {
		assert.Equal(t, "KrknScenarioRun", report[0].Kind)
		assert.Equal(t, types.UID("new-run"), report[0].UID)
	}

	// In an empty namespace, this only works if parents are restored first.
	run, report = restoreOwners(t, objects("old-graph", "old-run"), nil)
	assert.Len(t, run, 1)
	assert.Len(t, report, 1)
}

func TestRestore_KeepsOwnerThatIsNotInBackup(t *testing.T) {
	run := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknScenarioRun", "run-one", "test-ns", map[string]interface{}{
		"status": map[string]interface{}{"phase": "Failed"},
	})
	aiRun := metav1.OwnerReference{APIVersion: "krkn.krkn-chaos.dev/v1alpha1", Kind: "KrknAIRun", Name: "ai-one", UID: "ai-uid"}
	run.SetOwnerReferences([]metav1.OwnerReference{aiRun})
	report := makeUnstructured("v1", "ConfigMap", "krkn-report-run-one", "test-ns", nil)
	report.SetLabels(map[string]string{"app": "krkn-operator", "component": "reports", "krkn-scenario-run": "run-one"})
	objects := []runtime.Object{run, report}

	runOwners, reportOwners := restoreOwners(t, objects, objects)

	assert.Equal(t, []metav1.OwnerReference{aiRun}, runOwners)
	if assert.Len(t, reportOwners, 1) {
		assert.Equal(t, run.GetUID(), reportOwners[0].UID)
	}
}

func TestRestore_AppliesCloudCredentialsAndWorkflows(t *testing.T) {
	// The helper creates one archive section at a time; add the workflow section
	// to the same archive so validation and application are tested together.
	tmpDir := t.TempDir()
	backupDir := filepath.Join(tmpDir, backupDirName)
	assert.NoError(t, os.Mkdir(backupDir, 0700))
	workflowData := map[string]interface{}{
		"apiVersion": "v1", "kind": "List", "items": []interface{}{
			map[string]interface{}{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]interface{}{
					"name": "workflow-one",
					"labels": map[string]interface{}{
						"app.kubernetes.io/name":      "krkn-operator",
						"app.kubernetes.io/component": "file",
						workflowFilePurposeLabel:      workflowFilePurpose,
						workflowFileIDLabel:           "workflow-one-id",
					},
					"annotations": map[string]interface{}{workflowNameAnnotation: "workflow-one"},
				},
				"data": map[string]interface{}{"workflow.json": "{\"nodes\": []}"},
			},
		},
	}
	credentialsData := map[string]interface{}{
		"apiVersion": "v1", "kind": "List", "items": []interface{}{
			map[string]interface{}{
				"apiVersion": "v1", "kind": "Secret",
				"metadata": map[string]interface{}{
					"name": "aws-creds",
					"labels": map[string]interface{}{
						"app.kubernetes.io/name": "krkn-operator", "app.kubernetes.io/component": "cloud-credential",
					},
				},
				"data": map[string]interface{}{"access-key": "test-secret"},
			},
		},
	}
	encoded, err := json.Marshal(workflowData)
	assert.NoError(t, err)
	assert.NoError(t, os.WriteFile(filepath.Join(backupDir, "workflow-configmaps.json"), encoded, 0600))
	encoded, err = json.Marshal(credentialsData)
	assert.NoError(t, err)
	assert.NoError(t, os.WriteFile(filepath.Join(backupDir, "cloud-credential-secrets.json"), encoded, 0600))
	archivePath := filepath.Join(tmpDir, "combined.tar.gz")
	assert.NoError(t, createTarGz(archivePath, tmpDir, backupDirName))

	dynClient := newFakeDynamicClient()
	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{Namespace: "restore-ns", BackupPath: archivePath, AllowUnencrypted: true}))
	_, err = dynClient.Resource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}).Namespace("restore-ns").Get(context.Background(), "aws-creds", metav1.GetOptions{})
	assert.NoError(t, err)
	_, err = dynClient.Resource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}).Namespace("restore-ns").Get(context.Background(), "workflow-one", metav1.GetOptions{})
	assert.NoError(t, err)
}

func TestRestore_RollsBackWorkflowsWhenAnotherResourceFails(t *testing.T) {
	tmpDir := t.TempDir()
	backupDir := filepath.Join(tmpDir, backupDirName)
	assert.NoError(t, os.Mkdir(backupDir, 0700))

	workflow := makeWorkflowConfigMap("workflow-one", "workflow-one", "workflow-one-id", "source-ns")
	workflowData, err := json.Marshal(map[string]interface{}{
		"apiVersion": "v1", "kind": "List", "items": []interface{}{workflow.Object},
	})
	assert.NoError(t, err)
	assert.NoError(t, os.WriteFile(filepath.Join(backupDir, workflowConfigMapsFilename), workflowData, 0600))

	secretData, err := json.Marshal(map[string]interface{}{
		"apiVersion": "v1", "kind": "List", "items": []interface{}{map[string]interface{}{
			"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]interface{}{
				"name": "cloud-credentials",
				"labels": map[string]interface{}{
					"app.kubernetes.io/name":      "krkn-operator",
					"app.kubernetes.io/component": "cloud-credential",
				},
			},
		}},
	})
	assert.NoError(t, err)
	assert.NoError(t, os.WriteFile(filepath.Join(backupDir, "cloud-credential-secrets.json"), secretData, 0600))

	archivePath := filepath.Join(tmpDir, "failed-restore.tar.gz")
	assert.NoError(t, createTarGz(archivePath, tmpDir, backupDirName))

	dynClient := newFakeDynamicClient()
	dynClient.PrependReactor("create", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("simulated Secret create failure")
	})
	err = RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	})
	assert.ErrorContains(t, err, "resource failures")

	configmaps := dynClient.Resource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}).Namespace("restore-ns")
	_, getErr := configmaps.Get(context.Background(), "workflow-one", metav1.GetOptions{})
	assert.Error(t, getErr, "failed restore must not leave a workflow ConfigMap behind")
	_, getErr = configmaps.Get(context.Background(), workflowReservationName("workflow-one"), metav1.GetOptions{})
	assert.Error(t, getErr, "failed restore must not leave a workflow reservation behind")
}

func TestRestore_RollbackDoesNotDeleteUnappliedWorkflows(t *testing.T) {
	tmpDir := t.TempDir()
	backupDir := filepath.Join(tmpDir, backupDirName)
	assert.NoError(t, os.Mkdir(backupDir, 0700))

	workflow := makeWorkflowConfigMap("workflow-two", "workflow-two", "workflow-two-id", "source-ns")
	workflowData, err := json.Marshal(map[string]interface{}{
		"apiVersion": "v1", "kind": "List", "items": []interface{}{workflow.Object},
	})
	assert.NoError(t, err)
	assert.NoError(t, os.WriteFile(filepath.Join(backupDir, workflowConfigMapsFilename), workflowData, 0600))

	secretData, err := json.Marshal(map[string]interface{}{
		"apiVersion": "v1", "kind": "List", "items": []interface{}{map[string]interface{}{
			"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]interface{}{
				"name": "cloud-credentials",
				"labels": map[string]interface{}{
					"app.kubernetes.io/name":      "krkn-operator",
					"app.kubernetes.io/component": "cloud-credential",
				},
			},
		}},
	})
	assert.NoError(t, err)
	assert.NoError(t, os.WriteFile(filepath.Join(backupDir, "cloud-credential-secrets.json"), secretData, 0600))

	archivePath := filepath.Join(tmpDir, "failed-restore.tar.gz")
	assert.NoError(t, createTarGz(archivePath, tmpDir, backupDirName))

	dynClient := newFakeDynamicClient()

	// Fail workflow creation so the workflow is never applied, then inject a
	// "concurrent" ConfigMap with the same name. The rollback must not delete it.
	dynClient.PrependReactor("create", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction := action.(k8stesting.CreateAction)
		obj := createAction.GetObject().(*unstructured.Unstructured)
		if obj.GetLabels()[workflowFilePurposeLabel] == workflowFilePurpose {
			return true, nil, fmt.Errorf("simulated workflow create failure")
		}
		return false, nil, nil
	})
	dynClient.PrependReactor("create", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("simulated Secret create failure")
	})

	// Pre-create a ConfigMap with the same name as the workflow, simulating a
	// concurrent process creating it after the state snapshot.
	configmaps := dynClient.Resource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}).Namespace("restore-ns")
	concurrent := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      "workflow-two",
			"namespace": "restore-ns",
		},
		"data": map[string]interface{}{"owner": "concurrent-process"},
	}}
	_, err = configmaps.Create(context.Background(), concurrent, metav1.CreateOptions{})
	assert.NoError(t, err)

	err = RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	})
	assert.Error(t, err)

	surviving, getErr := configmaps.Get(context.Background(), "workflow-two", metav1.GetOptions{})
	assert.NoError(t, getErr, "rollback must not delete a ConfigMap that this restore never created")
	owner, _, _ := unstructured.NestedString(surviving.Object, "data", "owner")
	assert.Equal(t, "concurrent-process", owner, "the concurrent ConfigMap must be untouched")
}

func TestRestore_RollbackPreservesConcurrentWorkflowReservation(t *testing.T) {
	const namespace = "restore-ns"
	workflows := []interface{}{
		makeWorkflowConfigMap("file-one", "workflow-one", "file-one-id", namespace).Object,
		makeWorkflowConfigMap("file-two", "workflow-two", "file-two-id", namespace).Object,
		makeWorkflowConfigMap("file-three", "workflow-three", "file-three-id", namespace).Object,
	}
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1", "kind": "List", "items": workflows,
	}, workflowConfigMapsFilename)

	dynClient := newFakeDynamicClient()
	reservationName := workflowReservationName("workflow-one")
	reservationGets := 0
	injected := false
	reservationDeleted := false
	concurrentReservation := makeWorkflowReservation("workflow-one", "file-one-id", namespace)
	dynClient.PrependReactor("get", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getAction := action.(k8stesting.GetAction)
		if getAction.GetName() != reservationName {
			return false, nil, nil
		}
		reservationGets++
		if reservationGets == 3 { // validate, preflight, then apply
			injected = true
		}
		if reservationGets >= 3 {
			if reservationDeleted {
				return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, reservationName)
			}
			return true, concurrentReservation.DeepCopy(), nil
		}
		return false, nil, nil
	})
	dynClient.PrependReactor("delete", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.DeleteAction).GetName() == reservationName {
			reservationDeleted = true
			return true, nil, nil
		}
		return false, nil, nil
	})
	dynClient.PrependReactor("create", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if obj.GetName() == "file-three" {
			return true, nil, fmt.Errorf("simulated later workflow failure")
		}
		return false, nil, nil
	})

	err := RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        namespace,
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	})
	assert.Error(t, err)
	assert.True(t, injected)

	reservation, getErr := dynClient.Resource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}).Namespace(namespace).Get(context.Background(), reservationName, metav1.GetOptions{})
	assert.NoError(t, getErr, "rollback must not delete a reservation created concurrently")
	fileID, found, nestedErr := unstructured.NestedString(reservation.Object, "data", "fileID")
	assert.NoError(t, nestedErr)
	assert.True(t, found)
	assert.Equal(t, "file-one-id", fileID)
}

func TestRestore_RollbackPreservesConcurrentWorkflow(t *testing.T) {
	const namespace = "restore-ns"
	workflows := []interface{}{
		makeWorkflowConfigMap("file-one", "workflow-one", "file-one-id", namespace).Object,
		makeWorkflowConfigMap("file-two", "workflow-two", "file-two-id", namespace).Object,
		makeWorkflowConfigMap("file-three", "workflow-three", "file-three-id", namespace).Object,
	}
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1", "kind": "List", "items": workflows,
	}, workflowConfigMapsFilename)

	dynClient := newFakeDynamicClient()
	workflowName := "file-one"
	workflowGets := 0
	injected := false
	workflowDeleted := false
	concurrentWorkflow := makeWorkflowConfigMap(workflowName, "workflow-one", "file-one-id", namespace)
	concurrentWorkflow.Object["data"] = map[string]interface{}{"owner": "concurrent-process"}
	dynClient.PrependReactor("get", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getAction := action.(k8stesting.GetAction)
		if getAction.GetName() != workflowName {
			return false, nil, nil
		}
		workflowGets++
		if workflowGets == 2 { // preflight, then apply
			injected = true
		}
		if workflowGets >= 2 {
			if workflowDeleted {
				return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, workflowName)
			}
			return true, concurrentWorkflow.DeepCopy(), nil
		}
		return false, nil, nil
	})
	dynClient.PrependReactor("delete", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.DeleteAction).GetName() == workflowName {
			workflowDeleted = true
			return true, nil, nil
		}
		return false, nil, nil
	})
	dynClient.PrependReactor("create", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if obj.GetName() == "file-three" {
			return true, nil, fmt.Errorf("simulated later workflow failure")
		}
		return false, nil, nil
	})

	err := RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        namespace,
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	})
	assert.Error(t, err)
	assert.True(t, injected)

	workflow, getErr := dynClient.Resource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}).Namespace(namespace).Get(context.Background(), workflowName, metav1.GetOptions{})
	assert.NoError(t, getErr, "rollback must not delete a workflow created concurrently")
	owner, found, nestedErr := unstructured.NestedString(workflow.Object, "data", "owner")
	assert.NoError(t, nestedErr)
	assert.True(t, found)
	assert.Equal(t, "concurrent-process", owner)
}

func TestRestore_CreatesWorkflowNameReservation(t *testing.T) {
	const (
		namespace    = "restore-ns"
		workflowName = "restored workflow"
		fileID       = "workflow-source-id"
	)
	workflow := makeWorkflowConfigMap("file-"+fileID, workflowName, fileID, namespace)
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items":      []interface{}{workflow.Object},
	}, workflowConfigMapsFilename)

	dynClient := newFakeDynamicClient()
	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        namespace,
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	}))

	reservation, err := dynClient.Resource(schema.GroupVersionResource{
		Group: "", Version: "v1", Resource: "configmaps",
	}).Namespace(namespace).Get(context.Background(), workflowReservationName(workflowName), metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, fileReservationComponent, reservation.GetLabels()["app.kubernetes.io/component"])
	logicalName, found, err := unstructured.NestedString(reservation.Object, "data", "logicalName")
	assert.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, workflowName, logicalName)
	reservedFileID, found, err := unstructured.NestedString(reservation.Object, "data", "fileID")
	assert.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, fileID, reservedFileID)
}

func TestRestore_RejectsDestinationWorkflowNameConflict(t *testing.T) {
	const (
		namespace    = "restore-ns"
		workflowName = "duplicate workflow"
	)
	source := makeWorkflowConfigMap("file-source", workflowName, "source-id", namespace)
	destination := makeWorkflowConfigMap("file-destination", workflowName, "destination-id", namespace)
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items":      []interface{}{source.Object},
	}, workflowConfigMapsFilename)

	dynClient := newFakeDynamicClient(destination)
	err := RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        namespace,
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	})
	assert.ErrorContains(t, err, "workflow name \"duplicate workflow\" already exists")

	_, getErr := dynClient.Resource(schema.GroupVersionResource{
		Group: "", Version: "v1", Resource: "configmaps",
	}).Namespace(namespace).Get(context.Background(), "file-source", metav1.GetOptions{})
	assert.Error(t, getErr, "the conflicting workflow must not be restored")
}

func TestRestore_RejectsSameConfigMapNameWithDifferentWorkflowIdentity(t *testing.T) {
	const namespace = "restore-ns"
	source := makeWorkflowConfigMap("file-shared", "new workflow", "shared-id", namespace)
	destination := makeWorkflowConfigMap("file-shared", "old workflow", "shared-id", namespace)
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items":      []interface{}{source.Object},
	}, workflowConfigMapsFilename)

	dynClient := newFakeDynamicClient(destination)
	err := RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        namespace,
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	})
	assert.ErrorContains(t, err, "already exists with a different workflow identity")

	restored, getErr := dynClient.Resource(schema.GroupVersionResource{
		Group: "", Version: "v1", Resource: "configmaps",
	}).Namespace(namespace).Get(context.Background(), destination.GetName(), metav1.GetOptions{})
	assert.NoError(t, getErr)
	assert.Equal(t, "old workflow", restored.GetAnnotations()[workflowNameAnnotation])
}

func TestApplyWorkflowResource_DoesNotModifyConfigMapWhenReservationConflicts(t *testing.T) {
	const namespace = "restore-ns"
	workflow := makeWorkflowConfigMap("file-shared", "workflow", "source-id", namespace)
	destination := makeWorkflowConfigMap("file-shared", "workflow", "source-id", namespace)
	reservation := makeUnstructured("v1", "ConfigMap", workflowReservationName("workflow"), namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":      workflowReservationName("workflow"),
			"namespace": namespace,
			"labels": map[string]interface{}{
				"app.kubernetes.io/name":      "krkn-operator",
				"app.kubernetes.io/component": fileReservationComponent,
			},
		},
		"data": map[string]interface{}{
			"logicalName": "workflow",
			"fileID":      "different-id",
		},
	})

	dynClient := newFakeDynamicClient(destination, reservation)
	err := applyWorkflowResource(context.Background(), dynClient, namespace, workflow, &workflowRestoreState{
		originalWorkflow:    destination.DeepCopy(),
		originalReservation: reservation.DeepCopy(),
	})
	assert.ErrorContains(t, err, "reserved by another file")

	unchanged, getErr := dynClient.Resource(schema.GroupVersionResource{
		Group: "", Version: "v1", Resource: "configmaps",
	}).Namespace(namespace).Get(context.Background(), destination.GetName(), metav1.GetOptions{})
	assert.NoError(t, getErr)
	assert.Equal(t, "workflow", unchanged.GetAnnotations()[workflowNameAnnotation])
}

func TestApplyWorkflowResource_AllowsMatchingIdentity(t *testing.T) {
	const namespace = "restore-ns"
	workflow := makeWorkflowConfigMap("file-shared", "workflow", "source-id", namespace)
	workflow.Object["data"] = map[string]interface{}{"workflow.json": "new-content"}
	destination := makeWorkflowConfigMap("file-shared", "workflow", "source-id", namespace)
	destination.Object["data"] = map[string]interface{}{"workflow.json": "old-content"}
	reservation := makeUnstructured("v1", "ConfigMap", workflowReservationName("workflow"), namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":      workflowReservationName("workflow"),
			"namespace": namespace,
			"labels": map[string]interface{}{
				"app.kubernetes.io/name":      "krkn-operator",
				"app.kubernetes.io/component": fileReservationComponent,
			},
		},
		"data": map[string]interface{}{
			"logicalName": "workflow",
			"fileID":      "source-id",
		},
	})

	dynClient := newFakeDynamicClient(destination, reservation)
	assert.NoError(t, applyWorkflowResource(context.Background(), dynClient, namespace, workflow, &workflowRestoreState{
		originalWorkflow:    destination.DeepCopy(),
		originalReservation: reservation.DeepCopy(),
	}))

	updated, getErr := dynClient.Resource(schema.GroupVersionResource{
		Group: "", Version: "v1", Resource: "configmaps",
	}).Namespace(namespace).Get(context.Background(), destination.GetName(), metav1.GetOptions{})
	assert.NoError(t, getErr)
	data, found, dataErr := unstructured.NestedString(updated.Object, "data", "workflow.json")
	assert.NoError(t, dataErr)
	assert.True(t, found)
	assert.Equal(t, "new-content", data)
}

func makeWorkflowConfigMap(name, workflowName, fileID, namespace string) *unstructured.Unstructured {
	return makeUnstructured("v1", "ConfigMap", name, namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": namespace,
			"labels": map[string]interface{}{
				"app.kubernetes.io/name":      "krkn-operator",
				"app.kubernetes.io/component": "file",
				workflowFilePurposeLabel:      workflowFilePurpose,
				workflowFileIDLabel:           fileID,
			},
			"annotations": map[string]interface{}{workflowNameAnnotation: workflowName},
		},
		"data": map[string]interface{}{"workflow.json": "{\"nodes\": []}"},
	})
}

func makeWorkflowReservation(logicalName, fileID, namespace string) *unstructured.Unstructured {
	return makeUnstructured("v1", "ConfigMap", workflowReservationName(logicalName), namespace, map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":      workflowReservationName(logicalName),
			"namespace": namespace,
			"labels": map[string]interface{}{
				"app.kubernetes.io/name":      "krkn-operator",
				"app.kubernetes.io/component": fileReservationComponent,
			},
		},
		"data": map[string]interface{}{
			"logicalName": logicalName,
			"fileID":      fileID,
		},
	})
}

func TestRestore_RejectsUnlabeledCloudCredential(t *testing.T) {
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1", "kind": "List", "items": []interface{}{
			map[string]interface{}{
				"apiVersion": "v1", "kind": "Secret",
				"metadata": map[string]interface{}{
					"name":   "unapproved-cloud-secret",
					"labels": map[string]interface{}{"app.kubernetes.io/component": "cloud-credential"},
				},
			},
		},
	}, "cloud-credential-secrets.json")

	err := RestoreBackup(context.Background(), newFakeDynamicClient(), RestoreConfig{
		Namespace: "restore-ns", BackupPath: archivePath, AllowUnencrypted: true,
	})
	assert.ErrorContains(t, err, "not an operator cloud credential")
}

func TestRestore_ReplacesExistingResource(t *testing.T) {
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]interface{}{
				"name":   "same-name",
				"labels": map[string]interface{}{"app.kubernetes.io/component": "authentication"},
			},
			"data": map[string]interface{}{"new": "bmV3"},
		}},
	}, "auth-secrets.json")

	existing := makeUnstructured("v1", "Secret", "same-name", "restore-ns", map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":      "same-name",
			"namespace": "restore-ns",
		},
		"data": map[string]interface{}{"old": "b2xk"},
	})
	dynClient := newFakeDynamicClient(existing)
	assert.NoError(t, RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	}))

	secret, err := dynClient.Resource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}).Namespace("restore-ns").Get(context.Background(), "same-name", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, map[string]interface{}{"new": "bmV3"}, secret.Object["data"])
}

func TestRestore_PreservesKrknUserActiveStatus(t *testing.T) {
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{
			map[string]interface{}{
				"apiVersion": "krkn.krkn-chaos.dev/v1alpha1",
				"kind":       "KrknUser",
				"metadata":   map[string]interface{}{"name": "user1"},
				"spec":       map[string]interface{}{"username": "admin"},
				"status":     map[string]interface{}{"active": true},
			},
		},
	}, "krknuser.json")

	existing := makeUnstructured("krkn.krkn-chaos.dev/v1alpha1", "KrknUser", "user1", "restore-ns", nil)
	dynClient := newFakeDynamicClient(existing)

	err := RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	})
	assert.NoError(t, err)

	resource, err := dynClient.Resource(schema.GroupVersionResource{
		Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknusers",
	}).Namespace("restore-ns").Get(context.Background(), "user1", metav1.GetOptions{})
	assert.NoError(t, err)
	status, found, err := unstructured.NestedMap(resource.Object, "status")
	assert.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, true, status["active"])
}

func TestRestore_LegacyProviderConfigUsesMigrationHandler(t *testing.T) {
	tmpDir := t.TempDir()
	backupDir := filepath.Join(tmpDir, backupDirName)
	assert.NoError(t, os.Mkdir(backupDir, 0700))

	secret := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]interface{}{
				"name":   "restore-secret",
				"labels": map[string]interface{}{"app.kubernetes.io/component": "authentication"},
			},
		}},
	}
	provider := map[string]interface{}{
		"apiVersion": "krkn.krkn-chaos.dev/v1alpha1",
		"kind":       "List",
		"items": []interface{}{map[string]interface{}{
			"apiVersion": "krkn.krkn-chaos.dev/v1alpha1",
			"kind":       "KrknOperatorTargetProvider",
			"metadata":   map[string]interface{}{"name": "krkn-operator-acm"},
			"spec":       map[string]interface{}{"operator-name": "krkn-operator-acm", "active": true},
		}},
	}
	providerConfig := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name": "krkn-operator-acm-config",
				"labels": map[string]interface{}{
					"krkn.krkn-chaos.dev/provider-config": "true",
				},
			},
			"data": map[string]interface{}{
				"ACM_SECRET_LOCAL_CLUSTER": "application-manager",
			},
		}},
	}
	for filename, content := range map[string]interface{}{
		"auth-secrets.json":               secret,
		"krknoperatortargetprovider.json": provider,
		"provider-configmaps.json":        providerConfig,
	} {
		data, err := json.Marshal(content)
		assert.NoError(t, err)
		assert.NoError(t, os.WriteFile(filepath.Join(backupDir, filename), data, 0600))
	}
	archivePath := filepath.Join(tmpDir, "legacy-provider.tar.gz")
	assert.NoError(t, createTarGz(archivePath, tmpDir, backupDirName))

	var migrated []LegacyProviderConfig
	dynClient := newFakeDynamicClient()
	err := RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
		LegacyProviderConfigHandler: func(_ context.Context, configs []LegacyProviderConfig) error {
			migrated = configs
			return nil
		},
	})
	assert.NoError(t, err)
	assert.Equal(t, []LegacyProviderConfig{{
		Provider: "krkn-operator-acm",
		Values:   map[string]string{"ACM_SECRET_LOCAL_CLUSTER": "application-manager"},
	}}, migrated)

	_, err = dynClient.Resource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}).Namespace("restore-ns").Get(context.Background(), "krkn-operator-acm-config", metav1.GetOptions{})
	assert.Error(t, err, "legacy ConfigMap must not be copied directly")
	_, err = dynClient.Resource(schema.GroupVersionResource{Group: "krkn.krkn-chaos.dev", Version: "v1alpha1", Resource: "krknoperatortargetproviders"}).Namespace("restore-ns").Get(context.Background(), "krkn-operator-acm", metav1.GetOptions{})
	assert.Error(t, err, "provider registration must not be copied directly")
	_, err = dynClient.Resource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}).Namespace("restore-ns").Get(context.Background(), "restore-secret", metav1.GetOptions{})
	assert.NoError(t, err, "ordinary resources must still restore")
}

func TestRestore_ProviderOnlyArchiveUsesMigrationHandler(t *testing.T) {
	tmpDir := t.TempDir()
	backupDir := filepath.Join(tmpDir, backupDirName)
	assert.NoError(t, os.Mkdir(backupDir, 0700))

	providerConfig := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name": "krkn-operator-acm-config",
				"labels": map[string]interface{}{
					"krkn.krkn-chaos.dev/provider-config": "true",
				},
			},
			"data": map[string]interface{}{
				"ACM_SECRET_LOCAL_CLUSTER": "application-manager",
			},
		}},
	}
	data, err := json.Marshal(providerConfig)
	assert.NoError(t, err)
	assert.NoError(t, os.WriteFile(filepath.Join(backupDir, "provider-configmaps.json"), data, 0600))

	archivePath := filepath.Join(tmpDir, "provider-only.tar.gz")
	assert.NoError(t, createTarGz(archivePath, tmpDir, backupDirName))

	var migrated []LegacyProviderConfig
	err = RestoreBackup(context.Background(), newFakeDynamicClient(), RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
		LegacyProviderConfigHandler: func(_ context.Context, configs []LegacyProviderConfig) error {
			migrated = configs
			return nil
		},
	})
	assert.NoError(t, err)
	assert.Equal(t, []LegacyProviderConfig{{
		Provider: "krkn-operator-acm",
		Values:   map[string]string{"ACM_SECRET_LOCAL_CLUSTER": "application-manager"},
	}}, migrated)
}

func TestRestore_WarnsWhenProviderSettingsHaveNoMigrationHandler(t *testing.T) {
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1", "kind": "List", "items": []interface{}{
			map[string]interface{}{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]interface{}{
					"name":   "krkn-operator-config",
					"labels": map[string]interface{}{"krkn.krkn-chaos.dev/provider-config": "true"},
				},
				"data": map[string]interface{}{"KEY": "value"},
			},
		},
	}, "provider-configmaps.json")

	var warning string
	err := RestoreBackup(context.Background(), newFakeDynamicClient(), RestoreConfig{
		Namespace: "restore-ns", BackupPath: archivePath, AllowUnencrypted: true,
		WarningHandler: func(message string) {
			warning = message
		},
	})
	assert.NoError(t, err)
	assert.Equal(t, "provider settings were not restored: no provider migration handler was provided", warning)
}

func TestRestore_ValidatesEntireArchiveBeforeApplying(t *testing.T) {
	tmpDir := t.TempDir()
	backupDir := filepath.Join(tmpDir, backupDirName)
	assert.NoError(t, os.Mkdir(backupDir, 0700))

	valid := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]interface{}{
				"name":   "valid-secret",
				"labels": map[string]interface{}{"app.kubernetes.io/component": "authentication"},
			},
		}},
	}
	invalid := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]interface{}{"name": "not-allowed"},
		}},
	}
	for filename, data := range map[string]interface{}{
		"01-valid.json":   valid,
		"02-invalid.json": invalid,
	} {
		encoded, err := json.Marshal(data)
		assert.NoError(t, err)
		assert.NoError(t, os.WriteFile(filepath.Join(backupDir, filename), encoded, 0600))
	}
	archivePath := filepath.Join(tmpDir, "test-backup.tar.gz")
	assert.NoError(t, createTarGz(archivePath, tmpDir, backupDirName))

	dynClient := newFakeDynamicClient()
	err := RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "restore-ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "02-invalid.json")
	_, getErr := dynClient.Resource(schema.GroupVersionResource{
		Group: "", Version: "v1", Resource: "secrets",
	}).Namespace("restore-ns").Get(context.Background(), "valid-secret", metav1.GetOptions{})
	assert.Error(t, getErr)
}

func TestRestore_CleansUpTempDir(t *testing.T) {
	archivePath := createTestArchive(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []interface{}{
			map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata":   map[string]interface{}{"name": "s1"},
			},
		},
	}, "auth-secrets.json")

	dynClient := newFakeDynamicClient()
	_ = RestoreBackup(context.Background(), dynClient, RestoreConfig{
		Namespace:        "ns",
		BackupPath:       archivePath,
		AllowUnencrypted: true,
	})

	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "krkn-restore-*"))
	for _, m := range matches {
		t.Errorf("temp directory not cleaned up: %s", m)
	}
}

func TestExtractTarGz_PathTraversal(t *testing.T) {
	tmpDir := t.TempDir()
	archivePath := filepath.Join(tmpDir, "evil.tar.gz")

	f, err := os.Create(archivePath)
	assert.Nil(t, err)
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)

	hdr := &tar.Header{
		Name: "../../../etc/passwd",
		Mode: 0600,
		Size: 4,
	}
	assert.Nil(t, tw.WriteHeader(hdr))
	_, err = tw.Write([]byte("evil"))
	assert.Nil(t, err)
	tw.Close()
	gzw.Close()
	f.Close()

	destDir := t.TempDir()
	err = extractTarGz(archivePath, destDir)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "path traversal detected")
}

func TestGvrFromObject(t *testing.T) {
	tests := []struct {
		name       string
		apiVersion string
		kind       string
		wantGroup  string
		wantVer    string
		wantRes    string
		wantErr    bool
	}{
		{
			name:       "core secret",
			apiVersion: "v1",
			kind:       "Secret",
			wantGroup:  "",
			wantVer:    "v1",
			wantRes:    "secrets",
		},
		{
			name:       "custom resource",
			apiVersion: "krkn.krkn-chaos.dev/v1alpha1",
			kind:       "KrknUser",
			wantGroup:  "krkn.krkn-chaos.dev",
			wantVer:    "v1alpha1",
			wantRes:    "krknusers",
		},
		{
			name:    "missing apiVersion",
			kind:    "Secret",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := unstructured.Unstructured{Object: map[string]interface{}{}}
			if tt.apiVersion != "" {
				obj.Object["apiVersion"] = tt.apiVersion
			}
			if tt.kind != "" {
				obj.Object["kind"] = tt.kind
			}

			gvr, err := gvrFromObject(obj)
			if tt.wantErr {
				assert.NotNil(t, err)
				return
			}
			assert.Nil(t, err)
			assert.Equal(t, tt.wantGroup, gvr.Group)
			assert.Equal(t, tt.wantVer, gvr.Version)
			assert.Equal(t, tt.wantRes, gvr.Resource)
		})
	}
}

// helpers

func gvrFromObject(obj unstructured.Unstructured) (schema.GroupVersionResource, error) {
	apiVersion := obj.GetAPIVersion()
	if apiVersion == "" || obj.GetKind() == "" {
		return schema.GroupVersionResource{}, fmt.Errorf("missing apiVersion or kind")
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return schema.GroupVersionResource{}, fmt.Errorf("invalid apiVersion %q: %w", apiVersion, err)
	}
	return schema.GroupVersionResource{Group: gv.Group, Version: gv.Version, Resource: resourceNameForKind(obj.GetKind())}, nil
}

func createTestArchive(t *testing.T, listData map[string]interface{}, filename string) string {
	t.Helper()
	tmpDir := t.TempDir()
	backupDir := filepath.Join(tmpDir, backupDirName)
	assert.Nil(t, os.Mkdir(backupDir, 0700))

	data, err := json.Marshal(listData)
	assert.Nil(t, err)
	assert.Nil(t, os.WriteFile(filepath.Join(backupDir, filename), data, 0600))

	archivePath := filepath.Join(tmpDir, "test-backup.tar.gz")
	assert.Nil(t, createTarGz(archivePath, tmpDir, backupDirName))
	return archivePath
}

func listTarGzFiles(t *testing.T, archivePath string) []string {
	t.Helper()
	f, err := os.Open(archivePath)
	assert.Nil(t, err)
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	assert.Nil(t, err)
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	var files []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		assert.Nil(t, err)
		if !hdr.FileInfo().IsDir() {
			files = append(files, hdr.Name)
		}
	}
	return files
}

func readArchiveList(t *testing.T, archivePath, filename string) []interface{} {
	t.Helper()
	f, err := os.Open(archivePath)
	assert.NoError(t, err)
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	assert.NoError(t, err)
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		assert.NoError(t, err)
		if header.FileInfo().IsDir() || filepath.Base(header.Name) != filename {
			continue
		}
		data, err := io.ReadAll(tr)
		assert.NoError(t, err)
		var list struct {
			Items []interface{} `json:"items"`
		}
		assert.NoError(t, json.Unmarshal(data, &list))
		return list.Items
	}
	t.Fatalf("archive file %q not found", filename)
	return nil
}

func containsArchivePath(files []string, name string) bool {
	for _, file := range files {
		if strings.HasSuffix(file, "/"+name) || filepath.Base(file) == name {
			return true
		}
	}
	return false
}
