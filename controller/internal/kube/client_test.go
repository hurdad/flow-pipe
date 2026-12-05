package kube

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://127.0.0.1:6443
    insecure-skip-tls-verify: true
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user:
    token: not-a-real-token
`

// outOfCluster makes rest.InClusterConfig fail so the kubeconfig path is used.
func outOfCluster(t *testing.T) {
	t.Helper()
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
}

func TestNewFromKubeconfig(t *testing.T) {
	outOfCluster(t)
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(testKubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)

	c, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.Clientset == nil || c.Config == nil {
		t.Fatal("expected clientset and config")
	}
	if c.Config.Host != "https://127.0.0.1:6443" {
		t.Fatalf("host: %q", c.Config.Host)
	}
}

func TestNewMissingKubeconfig(t *testing.T) {
	outOfCluster(t)
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("KUBECONFIG", missing)

	_, err := New()
	if err == nil {
		t.Fatal("expected error for missing kubeconfig")
	}
	if !strings.Contains(err.Error(), missing) {
		t.Fatalf("error should name the kubeconfig path: %v", err)
	}
}

func TestNewInvalidClientConfig(t *testing.T) {
	outOfCluster(t)
	// A client certificate that is not PEM makes building the transport fail.
	bad := strings.Replace(testKubeconfig, "    token: not-a-real-token\n",
		"    client-certificate-data: Z2FyYmFnZQ==\n    client-key-data: Z2FyYmFnZQ==\n", 1)
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)

	if _, err := New(); err == nil {
		t.Fatal("expected error for invalid client certificate")
	}
}

func TestKubeconfigPath(t *testing.T) {
	t.Setenv("KUBECONFIG", "/explicit/config")
	if got := kubeconfigPath(); got != "/explicit/config" {
		t.Fatalf("got %q", got)
	}

	t.Setenv("KUBECONFIG", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := kubeconfigPath(); got != filepath.Join(home, ".kube", "config") {
		t.Fatalf("got %q", got)
	}

	t.Setenv("HOME", "")
	if got := kubeconfigPath(); got != "" {
		t.Fatalf("no home: got %q", got)
	}
}
