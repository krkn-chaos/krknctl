package utils

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/containers/podman/v5/pkg/machine/define"
	machineenv "github.com/containers/podman/v5/pkg/machine/env"
	"github.com/containers/podman/v5/pkg/machine/vmconfigs"
	krknctlconfig "github.com/krkn-chaos/krknctl/pkg/config"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/models"
	"github.com/stretchr/testify/assert"
	"k8s.io/client-go/tools/clientcmd"
)

func TestFlatten(t *testing.T) {
	conf, err := krknctlconfig.LoadConfig()
	assert.Nil(t, err)

	notExistingKubeconfig := "tests/data/not_existing"
	flatKubeconfigPath, err := PrepareKubeconfig(&notExistingKubeconfig, conf)
	assert.Nil(t, err)
	assert.Nil(t, flatKubeconfigPath)

	wrongKubeconfig := "tests/data/not_existing"
	wrongKubeconfigPath, err := PrepareKubeconfig(&wrongKubeconfig, conf)
	assert.Nil(t, err)
	assert.Nil(t, wrongKubeconfigPath)

	kubeconfigPath := "../../../tests/data/kubeconfig"
	flatKubeconfigPath, err = PrepareKubeconfig(&kubeconfigPath, conf)
	assert.Nil(t, err)
	assert.NotNil(t, flatKubeconfigPath)
	t.Cleanup(func() { _ = os.Remove(*flatKubeconfigPath) })

	kubeconfig, err := clientcmd.LoadFromFile(*flatKubeconfigPath)
	assert.Nil(t, err)
	assert.NotNil(t, kubeconfig)

	assert.NotEmpty(t, kubeconfig.Clusters)
	ca, err := os.ReadFile("../../../tests/data/test_ca")
	assert.Nil(t, err)
	cert, err := os.ReadFile("../../../tests/data/test_cert")
	assert.Nil(t, err)
	key, err := os.ReadFile("../../../tests/data/test_key")
	assert.Nil(t, err)

	for _, v := range kubeconfig.Clusters {
		assert.NotEmpty(t, v.CertificateAuthorityData)
		assert.Equal(t, ca, v.CertificateAuthorityData)
	}

	for _, auth := range kubeconfig.AuthInfos {
		assert.NotEmpty(t, auth.ClientCertificateData)
		assert.Equal(t, cert, auth.ClientCertificateData)
		assert.NotEmpty(t, auth.ClientKeyData)
		assert.Equal(t, key, auth.ClientKeyData)
	}

}

func TestCleanKubeconfigFiles(t *testing.T) {
	tmpDir := os.TempDir()
	conf, err := krknctlconfig.LoadConfig()
	assert.Nil(t, err)
	kubeconfigPath := "../../../tests/data/kubeconfig"
	flatKubeconfigPath, err := PrepareKubeconfig(&kubeconfigPath, conf)
	assert.Nil(t, err)
	assert.NotNil(t, flatKubeconfigPath)
	t.Cleanup(func() { _ = os.Remove(*flatKubeconfigPath) })

	_, err = os.Stat(*flatKubeconfigPath)
	assert.Nil(t, err)
	root := os.DirFS(tmpDir)
	mdFiles, err := fs.Glob(root, "krknctl-kubeconfig-*")
	assert.Nil(t, err)
	assert.Contains(t, mdFiles, filepath.Base(*flatKubeconfigPath))

	num, err := CleanKubeconfigFiles(conf)
	assert.Nil(t, err)
	assert.GreaterOrEqual(t, *num, 1)
	_, err = os.Stat(*flatKubeconfigPath)
	assert.True(t, os.IsNotExist(err))

	mdFiles, err = fs.Glob(root, "krkctl-kubeconifig-*")
	assert.Nil(t, err)
	assert.Equal(t, len(mdFiles), 0)
}

func TestCleanLogFiles(t *testing.T) {
	cwd, err := os.Getwd()
	assert.Nil(t, err)
	conf, err := krknctlconfig.LoadConfig()
	assert.Nil(t, err)
	nodename1 := "dummy-random"
	containername1 := GenerateContainerName(conf, "dummy-scenario", &nodename1)
	containername2 := GenerateContainerName(conf, "dummy-scenario", nil)
	filename1 := fmt.Sprintf("%s.log", containername1)
	filename2 := fmt.Sprintf("%s.log", containername2)
	// this one will be kept
	filename3 := "random-log.log"

	file, err := os.Create(filename1)
	assert.Nil(t, err)
	file.Close()
	file, err = os.Create(filename2)
	assert.Nil(t, err)
	file.Close()
	file, err = os.Create(filename3)
	assert.Nil(t, err)
	file.Close()

	root := os.DirFS(cwd)
	mdFiles, err := fs.Glob(root, "*.log")
	assert.Nil(t, err)
	assert.GreaterOrEqual(t, len(mdFiles), 3)
	num, err := CleanLogFiles(conf)
	assert.Nil(t, err)
	assert.Equal(t, *num, len(mdFiles)-1)

}

func TestGetSocketByContainerEnvironment(t *testing.T) {
	conf, err := krknctlconfig.LoadConfig()
	uid := 1337
	root := 0
	assert.Nil(t, err)
	if runtime.GOOS == "linux" {

		// not testing nil because might be root or user depending on the test environment
		socket, err := GetSocketByContainerEnvironment(models.Podman, conf, &uid)
		assert.Nil(t, err)
		assert.Equal(t, *socket, fmt.Sprintf(conf.PodmanLinuxSocketTemplate, uid))
		socket, err = GetSocketByContainerEnvironment(models.Podman, conf, &root)
		assert.Nil(t, err)
		assert.Equal(t, *socket, conf.PodmanSocketRoot)

		socket, err = GetSocketByContainerEnvironment(models.Docker, conf, nil)
		assert.Nil(t, err)
		assert.Equal(t, *socket, conf.DockerSocketRoot)
		socket, err = GetSocketByContainerEnvironment(models.Docker, conf, &uid)
		assert.Nil(t, err)
		assert.Equal(t, *socket, conf.DockerSocketRoot)
		socket, err = GetSocketByContainerEnvironment(models.Docker, conf, &root)
		assert.Nil(t, err)
		assert.Equal(t, *socket, conf.DockerSocketRoot)

		_, err = GetSocketByContainerEnvironment(models.Both, conf, &root)
		assert.NotNil(t, err)

	} else if runtime.GOOS == "darwin" {
		home, err := os.UserHomeDir()
		assert.Nil(t, err)
		// the machine socket fallback is covered by TestPodmanDarwinSocket
		restore := podmanMachineSocket
		podmanMachineSocket = func() (string, error) { return "", fmt.Errorf("no running podman machine") }
		defer func() { podmanMachineSocket = restore }()

		socket, err := GetSocketByContainerEnvironment(models.Podman, conf, &uid)
		assert.Nil(t, err)
		assert.Equal(t, *socket, fmt.Sprintf(conf.PodmanDarwinSocketTemplate, home))

		socket, err = GetSocketByContainerEnvironment(models.Podman, conf, &root)
		assert.Nil(t, err)
		assert.Equal(t, *socket, fmt.Sprintf(conf.PodmanDarwinSocketTemplate, home))

		socket, err = GetSocketByContainerEnvironment(models.Docker, conf, &uid)
		assert.Nil(t, err)
		assert.Equal(t, *socket, conf.DockerSocketRoot)

		socket, err = GetSocketByContainerEnvironment(models.Docker, conf, &root)
		assert.Nil(t, err)
		assert.Equal(t, *socket, conf.DockerSocketRoot)

		_, err = GetSocketByContainerEnvironment(models.Both, conf, &root)
		assert.NotNil(t, err)

	} else {
		assert.False(t, true, "😱")
	}
}

func TestPodmanDarwinSocket(t *testing.T) {
	conf, err := krknctlconfig.LoadConfig()
	assert.Nil(t, err)
	restore := podmanMachineSocket
	defer func() { podmanMachineSocket = restore }()
	machineSocket := "/var/folders/xy/T/podman/podman-machine-default-api.sock"
	podmanMachineSocket = func() (string, error) { return machineSocket, nil }

	// without podman-mac-helper there is no link under the home folder:
	// the running machine's API socket is used
	home := t.TempDir()
	assert.Equal(t, "unix://"+machineSocket, *podmanDarwinSocket(conf, home))

	// with podman-mac-helper the link exists and is used as before
	link := strings.TrimPrefix(fmt.Sprintf(conf.PodmanDarwinSocketTemplate, home), "unix://")
	assert.Nil(t, os.MkdirAll(filepath.Dir(link), 0o750))
	assert.Nil(t, os.WriteFile(link, nil, 0o600))
	assert.Equal(t, fmt.Sprintf(conf.PodmanDarwinSocketTemplate, home), *podmanDarwinSocket(conf, home))

	// no link and no running machine: the link path is returned, so runtime
	// detection reports that Podman is not available
	home = t.TempDir()
	podmanMachineSocket = func() (string, error) { return "", fmt.Errorf("no running podman machine") }
	assert.Equal(t, fmt.Sprintf(conf.PodmanDarwinSocketTemplate, home), *podmanDarwinSocket(conf, home))
}

// fakeMachineProvider reports the machines named in running as running. It
// implements only the provider methods the socket lookup calls.
type fakeMachineProvider struct {
	vmconfigs.VMProvider
	running map[string]bool
}

func (p fakeMachineProvider) VMType() define.VMType { return define.AppleHvVirt }

func (p fakeMachineProvider) State(mc *vmconfigs.MachineConfig, _ bool) (define.Status, error) {
	if p.running[mc.Name] {
		return define.Running, nil
	}
	return define.Stopped, nil
}

func TestPodmanRunningMachineSocket(t *testing.T) {
	home, configHome := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	provider := fakeMachineProvider{running: map[string]bool{}}
	restore := podmanMachineProviders
	defer func() { podmanMachineProviders = restore }()
	podmanMachineProviders = func() []vmconfigs.VMProvider { return []vmconfigs.VMProvider{provider} }

	// without Podman's machine folder nothing is looked up or created
	_, err := podmanRunningMachineSocket()
	assert.NotNil(t, err)
	_, err = os.Stat(filepath.Join(configHome, "containers"))
	assert.True(t, errors.Is(err, fs.ErrNotExist))

	machineDir := filepath.Join(configHome, "containers", "podman", "machine", "applehv")
	assert.Nil(t, os.MkdirAll(machineDir, 0o750))
	for _, name := range []string{"podman-machine-default", "other"} {
		assert.Nil(t, os.WriteFile(filepath.Join(machineDir, name+".json"), []byte(`{"Name":"`+name+`","Version":1}`), 0o600))
	}
	_, err = podmanRunningMachineSocket()
	assert.EqualError(t, err, "no running podman machine")

	// the running machine's API socket is used, whether or not it is the default one
	provider.running["other"] = true
	dirs, err := machineenv.GetMachineDirs(define.AppleHvVirt)
	assert.Nil(t, err)
	want := filepath.Join(dirs.RuntimeDir.GetPath(), "other-api.sock")
	if runtime.GOOS == "darwin" && len(want) > define.MaxSocketPathLength {
		// too long for a socket: Podman links it from ~/.podman, as
		// `podman machine inspect` reports it
		want = filepath.Join(home, ".podman", "other-api.sock")
	}
	socket, err := podmanRunningMachineSocket()
	assert.Nil(t, err)
	assert.Equal(t, want, socket)
}

func TestDetectContainerRuntime(t *testing.T) {
	// **** WARNING
	// Works only on Github Action where both the platforms are installed
	// or on systems where both the platform are installed
	conf, err := krknctlconfig.LoadConfig()
	assert.Nil(t, err)

	cont, err := DetectContainerRuntime(conf)
	assert.Nil(t, err)
	assert.Equal(t, *cont, models.Both)
}

func TestGenerateContainerName(t *testing.T) {
	conf, err := krknctlconfig.LoadConfig()
	assert.Nil(t, err)
	nodename := "dummy-random"
	scenarioname := "dummy-scenario"
	renode, err := regexp.Compile(fmt.Sprintf("%s-%s-[0-9]+", conf.ContainerPrefix, nodename))
	assert.Nil(t, err)
	rescenario, err := regexp.Compile(fmt.Sprintf("%s-%s-[0-9]+", conf.ContainerPrefix, scenarioname))
	assert.Nil(t, err)

	containerscenario := GenerateContainerName(conf, scenarioname, nil)
	assert.True(t, rescenario.MatchString(containerscenario))

	containernode := GenerateContainerName(conf, scenarioname, &nodename)
	assert.True(t, renode.MatchString(containernode))

}

func TestEnvironmentFromString(t *testing.T) {

	defer func() {
		if r := recover(); r == nil {
			assert.Fail(t, "unknown string did not panic")
		}
	}()

	podman := EnvironmentFromString("podman")
	assert.Equal(t, podman, models.Podman)

	docker := EnvironmentFromString("docker")
	assert.Equal(t, docker, models.Docker)

	both := EnvironmentFromString("both")
	assert.Equal(t, both, models.Both)

	EnvironmentFromString("unknown")

}

func TestMaskString(t *testing.T) {
	cleanStr := "str123456"
	maskedStr := MaskString(cleanStr)
	assert.Equal(t, maskedStr, "str******")
	shortStr := "str"
	maskedStr = MaskString(shortStr)
	assert.Equal(t, maskedStr, shortStr)
}
