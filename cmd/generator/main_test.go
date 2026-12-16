package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"text/template"
	"time"

	"github.com/crossplane/upjet/v2/pkg/pipeline/templates"
	"github.com/oracle/provider-oci/hack"

	"github.com/google/cel-go/cel"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func TestGeneratedChildTenancyRetention(t *testing.T) {
	for _, tc := range []struct {
		group  string
		legacy bool
	}{
		{group: "tenantmanagercontrolplane.oci.upbound.io", legacy: true},
		{group: "tenantmanagercontrolplane.oci.m.upbound.io"},
	} {
		t.Run(tc.group, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "package", "crds", tc.group+"_childtenancies.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			var crd apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(data, &crd); err != nil {
				t.Fatal(err)
			}
			for _, version := range crd.Spec.Versions {
				schema := version.Schema.OpenAPIV3Schema.Properties["spec"]
				policies := schema.Properties["managementPolicies"]
				var management []string
				if err := json.Unmarshal(policies.Default.Raw, &management); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(management, []string{"Observe", "Create"}) {
					t.Errorf("managementPolicies = %v, want [Observe Create]", management)
				}

				for _, action := range []string{"Delete", "*"} {
					actions := policies.Items.Schema.Enum
					if slices.ContainsFunc(actions, func(value apiextensionsv1.JSON) bool {
						return string(value.Raw) == strconv.Quote(action)
					}) {
						t.Errorf("allowed management action %q", action)
					}
				}
				if tc.legacy {
					policy := schema.Properties["deletionPolicy"]
					want := strconv.Quote("Orphan")
					if string(policy.Default.Raw) != want {
						t.Errorf("deletionPolicy default = %s, want %s", policy.Default.Raw, want)
					}
					if len(policy.Enum) != 1 || string(policy.Enum[0].Raw) != want {
						t.Errorf("deletionPolicy enum = %v, want only Orphan", policy.Enum)
					}
				}
			}
		})
	}
}

func TestShardingWorkflowWaitsForInsert(t *testing.T) {
	for _, failure := range []string{"", "create", "synced", "ready", "pending"} {
		t.Run("failure="+failure, func(t *testing.T) {
			root := t.TempDir()
			log := filepath.Join(root, "commands")
			stub := `#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >> "$COMMAND_LOG"
case "$*" in
  *'create -f insert.yaml'*)
    [[ "$FAIL_STEP" != create ]] || exit 1
    printf '%s\n' 'distributeddatabasesinsert.example/insert-001'
    ;;
  *'wait --for=condition=Synced=True '*) [[ "$FAIL_STEP" != synced ]] || exit 1 ;;
  *'wait --for=condition=Ready=True '*) [[ "$FAIL_STEP" != ready ]] || exit 1 ;;
  *'wait --for=jsonpath='*) [[ "$FAIL_STEP" != pending ]] || exit 1 ;;
esac
`
			if err := os.WriteFile(filepath.Join(root, "kubectl"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := makeWorkflowCommand(t, "configure-sharding-after-insert", "INSERT_MANIFEST=insert.yaml", "CONFIGURE_MANIFEST=configure.yaml", "KUBECTL_ARGS=--namespace=tenant")
			cmd.Env = append(os.Environ(), "PATH="+root+":"+os.Getenv("PATH"), "COMMAND_LOG="+log, "FAIL_STEP="+failure)
			out, err := cmd.CombinedOutput()
			if (err != nil) != (failure != "") {
				t.Fatalf("workflow: %v, %s", err, out)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			commands := string(data)
			if strings.Contains(commands, "create -f configure.yaml") != (failure == "") {
				t.Fatalf("unexpected configure submission: %s", commands)
			}
			if failure == "" {
				lines := strings.Split(strings.TrimSpace(commands), "\n")
				if len(lines) != 5 || !strings.Contains(lines[3], "actionPending") || !strings.Contains(lines[4], "configure.yaml") {
					t.Fatalf("wrong sequencing: %s", commands)
				}
			}
		})
	}
}

func TestDocsCacheCannotSwitchParentCheckout(t *testing.T) {
	isolateGitRepositoryEnvironment(t)
	root := t.TempDir()
	global := filepath.Join(root, "gitconfig")
	if err := os.WriteFile(global, []byte("[commit]\n gpgsign = true\n[gpg]\n program = /usr/bin/false\n[tag]\n gpgsign = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	parent := filepath.Join(root, "parent")
	upstream := filepath.Join(root, "upstream")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-C", dir}, args...)...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v, %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	for _, dir := range []string{parent, upstream} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q", "--template=")
		git(dir, "config", "user.name", "Test")
		git(dir, "config", "user.email", "test@example.invalid")
		if err := os.WriteFile(filepath.Join(dir, "fixture"), []byte(dir), 0o644); err != nil {
			t.Fatal(err)
		}
		git(dir, "add", "fixture")
		git(dir, "commit", "-qm", "fixture")
	}
	git(upstream, "tag", "v9.16.0")
	head := git(parent, "rev-parse", "HEAD")
	run := func(cache, repo string) error {
		t.Helper()
		cmd := makeWorkflowCommand(t, "pull-docs", "WORK_DIR="+filepath.Dir(cache), "TERRAFORM_PROVIDER_SOURCE="+filepath.Base(cache), "TERRAFORM_PROVIDER_REPO="+repo, "TERRAFORM_PROVIDER_VERSION=9.16.0", "TERRAFORM_DOCS_PATH=website/docs/r")
		output, err := cmd.CombinedOutput()
		t.Logf("pull docs output: %s", output)
		return err
	}
	cache := filepath.Join(parent, ".work", "oracle", "oci")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := run(cache, upstream); err == nil {
		t.Fatal("accepted cache owned by parent checkout")
	}
	if git(parent, "rev-parse", "HEAD") != head {
		t.Fatal("parent HEAD changed")
	}
	if _, err := os.Stat(filepath.Join(parent, "fixture")); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(parent, ".work", "new-cache")
	if err := run(missing, filepath.Join(root, "missing-upstream")); err == nil {
		t.Fatal("expected clone failure")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("failed clone published a cache: %v", err)
	}
	if err := run(missing, upstream); err != nil {
		t.Fatal(err)
	}
	if git(missing, "rev-parse", "HEAD") != git(upstream, "rev-parse", "HEAD") {
		t.Fatal("wrong release")
	}
	git(missing, "tag", "-d", "v9.16.0")
	if err := run(missing, upstream); err != nil {
		t.Fatalf("cached checkout release fetch failed: %v", err)
	}
	if err := run(missing, filepath.Join(root, "wrong-upstream")); err == nil {
		t.Fatal("accepted a matching tag from the wrong repository")
	}
	if err := os.Rename(upstream, upstream+"-offline"); err != nil {
		t.Fatal(err)
	}
	if err := run(missing, upstream); err != nil {
		t.Fatalf("offline correct-origin cache failed: %v", err)
	}
	if git(parent, "rev-parse", "HEAD") != head {
		t.Fatal("parent HEAD changed during retry")
	}
}

// Run the actual workflow recipes in isolation from unrelated build prerequisites.
func makeWorkflowCommand(t *testing.T, target string, variables ...string) *exec.Cmd {
	t.Helper()
	data, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	_, recipes, found := strings.Cut(string(data), "# OCI workflow targets\n")
	if !found {
		t.Fatal("workflow targets missing from Makefile")
	}
	recipes, _, found = strings.Cut(recipes, "# Go resolves")
	if !found {
		t.Fatal("workflow target boundary missing from Makefile")
	}
	path := filepath.Join(t.TempDir(), "Makefile")
	if err := os.WriteFile(path, []byte(recipes), 0o644); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"--no-print-directory", "-f", path, target}, variables...)
	args = append(args, "OCI_DOCS_CACHE_RUNNER="+shellQuote(os.Args[0])+" -test.run=TestDocsCacheHelper --")
	return exec.Command("make", args...)
}

func TestGenerateServiceControllerSetupPackages(t *testing.T) {
	root := t.TempDir()
	content := []byte("package controller\n")
	for _, scope := range []string{"cluster", "namespaced"} {
		controllerRoot := filepath.Join(root, "internal", "controller", scope)
		if err := os.MkdirAll(filepath.Join(controllerRoot, "identity"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(controllerRoot, "zz_identity_setup.go"), content, 0o644); err != nil {
			t.Fatal(err)
		}
		// Config intentionally has no service-specific target. Monolith's
		// target is created by the generator because it aggregates all services.
		for _, service := range []string{"config", "monolith"} {
			if err := os.WriteFile(filepath.Join(controllerRoot, "zz_"+service+"_setup.go"), content, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := generateServiceControllerSetupPackages(root); err != nil {
		t.Fatalf("generateServiceControllerSetupPackages() error = %v", err)
	}
	for _, scope := range []string{"cluster", "namespaced"} {
		for _, service := range []string{"identity", "monolith"} {
			got, err := os.ReadFile(filepath.Join(root, "internal", "controller", scope, service, "zz_setup.go"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(content) {
				t.Fatalf("generated %s/%s setup = %q, want %q", scope, service, got, content)
			}
		}
	}
}

func TestGenerateServiceControllerSetupPackagesRejectsMissingServiceDirectory(t *testing.T) {
	root := t.TempDir()
	for _, scope := range []string{"cluster", "namespaced"} {
		controllerRoot := filepath.Join(root, "internal", "controller", scope)
		if err := os.MkdirAll(controllerRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(controllerRoot, "zz_identity_setup.go"), []byte("package controller\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := generateServiceControllerSetupPackages(root); err == nil {
		t.Fatal("generateServiceControllerSetupPackages() error = nil, want missing service directory error")
	}
}

func TestAPIPackageForGroup(t *testing.T) {
	tests := map[string]struct {
		group string
		want  apiPackage
	}{
		"cluster": {
			group: "identity.oci.upbound.io",
			want:  apiPackage{scope: "cluster", service: "identity", version: "v1alpha1"},
		},
		"namespaced": {
			group: "identity.oci.m.upbound.io",
			want:  apiPackage{scope: "namespaced", service: "identity", version: "v1alpha1"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := apiPackageForGroup(tt.group, "v1alpha1")
			if err != nil {
				t.Fatalf("apiPackageForGroup() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("apiPackageForGroup() = %#v, want %#v", got, tt.want)
			}
		})
	}
	if _, err := apiPackageForGroup("example.com", "v1alpha1"); err == nil {
		t.Fatal("apiPackageForGroup() error = nil, want unsupported group error")
	}
}

func TestWriteServiceAPIScheme(t *testing.T) {
	root := t.TempDir()
	packages := map[apiPackage]struct{}{
		{scope: "cluster", service: "identity", version: "v1alpha1"}: {},
		{scope: "namespaced", version: "v1beta1"}:                    {},
	}
	for pkg := range packages {
		dir := filepath.Join(root, "apis", pkg.scope)
		if pkg.service != "" {
			dir = filepath.Join(dir, pkg.service)
		}
		if err := os.MkdirAll(filepath.Join(dir, pkg.version), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := writeServiceAPIScheme(root, "identity", packages); err != nil {
		t.Fatalf("writeServiceAPIScheme() error = %v", err)
	}
	content, err := os.ReadFile(filepath.Join(root, "internal", "apis", "runtime", "identity", "zz_scheme.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"apis/cluster/identity/v1alpha1",
		"apis/namespaced/v1beta1",
		"SchemeBuilder.AddToScheme",
	} {
		if !strings.Contains(string(content), want) {
			t.Errorf("generated scheme does not contain %q", want)
		}
	}
}

// The subprocess exercises the same advisory-lock entry point as the CLI.
func TestDocsCacheHelper(t *testing.T) {
	if os.Getenv("OCI_PULL_DOCS_SCRIPT") == "" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			if err := runDocsCache(os.Args[i+1:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
	t.Fatal("missing helper arguments")
}

func TestDocsCacheLockFollowsWorkerAfterOwnerKill(t *testing.T) {
	isolateGitRepositoryEnvironment(t)
	root := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	upstream, cache := filepath.Join(root, "origin"), filepath.Join(root, "cache")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		command := exec.Command(realGit, append([]string{"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-C", dir}, args...)...)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	if err := os.MkdirAll(filepath.Join(upstream, "website/docs/r"), 0755); err != nil {
		t.Fatal(err)
	}
	git(upstream, "init", "-q", "--template=")
	git(upstream, "config", "user.name", "Test")
	git(upstream, "config", "user.email", "test@example.invalid")
	for _, version := range []string{"v1", "v2"} {
		if err := os.WriteFile(filepath.Join(upstream, "website/docs/r/version"), []byte(version), 0644); err != nil {
			t.Fatal(err)
		}
		git(upstream, "add", ".")
		git(upstream, "commit", "-qm", version)
		git(upstream, "tag", version)
	}
	git(root, "clone", "-q", upstream, cache)
	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	_, script, ok := strings.Cut(string(makefile), "define OCI_PULL_DOCS_SCRIPT\n")
	if !ok {
		t.Fatal("missing docs script")
	}
	script, _, ok = strings.Cut(script, "\nendef")
	if !ok {
		t.Fatal("missing docs script end")
	}
	script = strings.ReplaceAll(script, "$$", "$")
	marker, release, done := filepath.Join(root, "paused"), filepath.Join(root, "release"), filepath.Join(root, "done")
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	wrapper := `#!/usr/bin/env bash
set -eu
if [[ "$*" == *'checkout --quiet --detach refs/tags/v1'* ]]; then
 printf paused > "$PAUSE_MARKER"
 while [[ ! -e "$RELEASE_MARKER" ]]; do sleep 0.02; done
fi
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0755); err != nil {
		t.Fatal(err)
	}
	helper := func(version string) *exec.Cmd {
		command := exec.Command(os.Args[0], "-test.run=^TestDocsCacheHelper$", "--", cache, upstream, version, "website/docs/r")
		command.Env = append(os.Environ(), "OCI_PULL_DOCS_SCRIPT="+script, "PATH="+bin+":"+os.Getenv("PATH"), "REAL_GIT="+realGit, "PAUSE_MARKER="+marker, "RELEASE_MARKER="+release)
		return command
	}
	old := helper("v1")
	old.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	old.Env = append(old.Env, "OCI_PULL_DOCS_SCRIPT="+script+"\nprintf done > \"$WORKER_DONE\"", "WORKER_DONE="+done)
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(done); err != nil {
			_ = syscall.Kill(-old.Process.Pid, syscall.SIGKILL)
		}
		_ = old.Wait()
	})
	waitFile := func(path string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Stat(path); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("worker did not reach %s", filepath.Base(path))
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFile(marker)
	assertBusy := func() {
		t.Helper()
		output, err := helper("v2").CombinedOutput()
		if err == nil || !strings.Contains(string(output), "docs cache is in use") {
			t.Fatalf("cache worker lost its lock: %v %s", err, output)
		}
	}
	assertBusy()
	if err := old.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = old.Wait()
	// The old checkout is still pending, so allowing a retry here is unsafe.
	assertBusy()
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitFile(done)
	deadline := time.Now().Add(10 * time.Second)
	for {
		output, err := helper("v2").CombinedOutput()
		if err == nil {
			break
		}
		if time.Now().After(deadline) || !strings.Contains(string(output), "docs cache is in use") {
			t.Fatalf("retry after worker exit: %v %s", err, output)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := runDocsCacheReader([]string{cache, upstream, "v1", "website/docs/r", "true"}); err == nil {
		t.Fatal("scraper accepted a checkout at the wrong release")
	}
	if err := runDocsCacheReader([]string{cache, upstream, "v2", "website/docs/r", "true"}); err != nil {
		t.Fatalf("scraper rejected the expected checkout: %v", err)
	}
	if got, want := git(cache, "rev-parse", "HEAD"), git(upstream, "rev-parse", "v2"); got != want {
		t.Fatalf("orphaned worker overwrote release: got %s want %s", got, want)
	}
	contents, err := os.ReadFile(filepath.Join(cache, "website/docs/r/version"))
	if err != nil || string(contents) != "v2" {
		t.Fatalf("wrong docs release after retry: %v %s", err, contents)
	}
}

func TestDocsCacheReaderValidatesTaggedInputs(t *testing.T) {
	isolateGitRepositoryEnvironment(t)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	cache := t.TempDir()
	upstream := filepath.Join(t.TempDir(), "origin")
	const docsPath = "website/docs/r"
	const doc = docsPath + "/resource.md"
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-C", cache}, args...)...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v, %s", args, err, output)
		}
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cache, path), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(path string) {
		t.Helper()
		if err := os.Remove(filepath.Join(cache, path)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(cache, docsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "--template=")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.invalid")
	git("remote", "add", "origin", upstream)
	write(doc, "tagged markdown")
	write("README.md", "outside scrape path")
	write(".gitignore", "ignored*.md\n")
	git("add", ".")
	git("commit", "-qm", "docs release")
	git("tag", "v1")
	git("sparse-checkout", "set", docsPath)

	output := filepath.Join(t.TempDir(), "provider-metadata.yaml")
	run := func(cache, repository, docsPath string) error {
		return runDocsCacheReader([]string{cache, repository, "v1", docsPath, "touch", output})
	}
	reject := func(cache, repository, docsPath, reason string) {
		t.Helper()
		if err := run(cache, repository, docsPath); err == nil {
			t.Errorf("scraper accepted %s", reason)
		}
		if _, err := os.Stat(output); !os.IsNotExist(err) {
			t.Fatalf("scraper ran with %s: %v", reason, err)
		}
	}

	reject(filepath.Join(cache, "website", "docs"), upstream, "r", "a directory inside the parent repository")
	reject(cache, upstream+"-other", docsPath, "the wrong origin")
	reject(cache, upstream, "../r", "a docs path outside the cache")
	write(doc, "dirty markdown")
	reject(cache, upstream, docsPath, "modified tracked documentation")
	git("add", doc)
	reject(cache, upstream, docsPath, "staged documentation")
	git("restore", "--staged", "--worktree", doc)

	for _, name := range []string{"untracked.md", "ignored-extra.md"} {
		path := filepath.Join(docsPath, name)
		write(path, "extra markdown")
		reject(cache, upstream, docsPath, name)
		remove(path)
	}
	git("update-index", "--assume-unchanged", doc)
	write(doc, "hidden working-tree change")
	reject(cache, upstream, docsPath, "documentation marked assume-unchanged")
	git("update-index", "--no-assume-unchanged", doc)
	git("restore", doc)

	write("README.md", "unrelated tracked change")
	write("ignored-outside.md", "unrelated ignored file")
	if err := run(cache, upstream, docsPath); err != nil {
		t.Fatalf("scraper rejected clean tagged docs beside unrelated changes: %v", err)
	}
	if _, err := os.Stat(output); err != nil {
		t.Fatalf("scraper did not write its output: %v", err)
	}
}

func TestDNSExamplesPreserveDocuments(t *testing.T) {
	root := t.TempDir()
	for _, scope := range []string{"cluster", "namespaced"} {
		for _, kind := range []string{"resolver", "resolverendpoint"} {
			path := filepath.Join(root, "examples-generated", scope, "dns", "v1alpha1", kind+".yaml")
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			input := ""
			for _, name := range []string{"first", "second"} {
				input += "---\napiVersion: example/v1\nkind: Resolver\nmetadata:\n  name: " + name + "\nspec:\n  forProvider:\n    resolverIdSelector: {}\n"
			}
			input += "---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: supporting-secret\nstringData:\n  example: unchanged\n"
			if err := os.WriteFile(path, []byte(input), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := configureDNSExamples(root); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"cluster", "namespaced"} {
		for _, kind := range []string{"resolver", "resolverendpoint"} {
			b, err := os.ReadFile(filepath.Join(root, "examples-generated", scope, "dns", "v1alpha1", kind+".yaml"))
			if err != nil {
				t.Fatal(err)
			}
			decoder := yamlutil.NewYAMLOrJSONDecoder(bytes.NewReader(b), 4096)
			for _, name := range []string{"first", "second"} {
				var doc map[string]any
				if err := decoder.Decode(&doc); err != nil {
					t.Fatal(err)
				}
				if doc["metadata"].(map[string]any)["name"] != name {
					t.Fatal("lost document order")
				}
				params := doc["spec"].(map[string]any)["forProvider"].(map[string]any)
				if _, ok := params["resolverIdSelector"]; ok {
					t.Fatal("selector retained")
				}
				if params["resolverId"] != "${var.existing_vcn_resolver_ocid}" {
					t.Fatal("missing literal resolver")
				}
			}
			var supporting map[string]any
			if err := decoder.Decode(&supporting); err != nil {
				t.Fatal(err)
			}
			if supporting["kind"] != "Secret" || supporting["stringData"].(map[string]any)["example"] != "unchanged" {
				t.Fatalf("changed supporting document: %#v", supporting)
			}
			if _, exists := supporting["spec"]; exists {
				t.Fatal("DNS fields were added to a supporting document")
			}
			var extra map[string]any
			if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
				t.Fatalf("unexpected document: %v", err)
			}
		}
	}
}

func TestChildTenancyCreationPolicyValidation(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("self", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range []string{"oci", "oci.m"} {
		b, err := os.ReadFile("../../package/crds/tenantmanagercontrolplane." + group + ".upbound.io_childtenancies.yaml")
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(b, &crd); err != nil {
			t.Fatal(err)
		}
		for _, version := range crd.Spec.Versions {
			for _, policy := range []string{"Create", "MustCreate", "Orphan", "Observe"} {
				for _, present := range []bool{false, true} {
					params := map[string]any{}
					if present {
						for _, name := range []string{"adminEmail", "compartmentId", "homeRegion", "tenancyName"} {
							params[name] = "example"
						}
					}
					for _, rule := range version.Schema.OpenAPIV3Schema.Properties["spec"].XValidations {
						ast, issues := env.Compile(rule.Rule)
						if issues.Err() != nil {
							t.Fatal(issues.Err())
						}
						program, err := env.Program(ast)
						if err != nil {
							t.Fatal(err)
						}
						result, _, err := program.Eval(map[string]any{"self": map[string]any{"managementPolicies": []string{policy}, "forProvider": params}})
						if err != nil {
							t.Fatal(err)
						}
						want := present || policy == "Observe"
						if result.Value() != want {
							t.Errorf("%s policy=%s present=%v rule=%s result=%v", group, policy, present, rule.Rule, result)
						}
					}
				}
			}
		}
	}
}

func TestShardingWorkflowResumesExistingInsert(t *testing.T) {
	root := t.TempDir()
	log := filepath.Join(root, "commands")
	script := `#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >> "$COMMAND_LOG"
if [[ "$*" == *'get -f insert.yaml'* ]]; then printf '%s\n' 'distributeddatabasesinsert.example/insert-001'; fi
`
	if err := os.WriteFile(filepath.Join(root, "kubectl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := makeWorkflowCommand(t, "configure-sharding-after-insert", "INSERT_MANIFEST=insert.yaml", "CONFIGURE_MANIFEST=configure.yaml", "RESUME_INSERT=true")
	cmd.Env = append(os.Environ(), "PATH="+root+":"+os.Getenv("PATH"), "COMMAND_LOG="+log)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("resume: %v %s", err, out)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	commands := string(b)
	if strings.Contains(commands, "create -f insert.yaml") || !strings.HasPrefix(commands, "get -f insert.yaml") || !strings.Contains(commands, "create -f configure.yaml") {
		t.Fatalf("unsafe resume: %s", commands)
	}
}

func TestDatabaseRecoveryCoversStandaloneActions(t *testing.T) {
	source := controllerTemplateWithDatabaseRecovery(`{{ .Imports }}
var initializers managed.InitializerChain
tjcontroller.NewTerraformPluginSDKAsyncConnector(mgr.GetClient(), nil)
tjcontroller.WithTerraformPluginSDKAsyncManagementPolicies(o.Features.Enabled({{ .FeaturesPackageAlias }}EnableBetaManagementPolicies))
tjcontroller.NewOperationTrackerFinalizer(o.OperationTrackerStore, xpresource.NewAPIFinalizer(mgr.GetClient(), managed.FinalizerName))`)
	tmpl, err := template.New("controller").Parse(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"oci_distributed_database_distributed_databases_remove",
		"oci_distributed_database_distributed_databases_remove_dg",
		"oci_distributed_database_distributed_autonomous_databases_remove",
		"oci_distributed_database_distributed_autonomous_databases_remove_dg",
		"oci_distributed_database_distributed_databases_add_gds_control_node",
		"oci_distributed_database_distributed_autonomous_databases_add_gds_control_node",
		"oci_distributed_database_distributed_database_private_endpoint",
	} {
		var out bytes.Buffer
		if err := tmpl.Execute(&out, map[string]any{"ResourceType": name, "Imports": ""}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "ociclients.NewCheckpointingSDKConnector(mgr.GetClient(), mgr.GetAPIReader(), o.Features.Enabled(features.EnableBetaManagementPolicies),") ||
			!strings.Contains(out.String(), "ociclients.NewDatabaseRecoveryFinalizer(") ||
			!strings.Contains(out.String(), "ociclients.NewDatabaseCreateRecoveryInitializer(mgr.GetClient(), mgr.GetAPIReader(), o.SetupFn, o.Features.Enabled(features.EnableBetaManagementPolicies))") ||
			strings.Contains(out.String(), "WithTerraformPluginSDKAsyncManagementPolicies") {
			t.Fatalf("%s lacks recovery: %s", name, out.String())
		}
	}
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func isolateGitRepositoryEnvironment(t *testing.T) {
	t.Helper()
	output, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range append(strings.Fields(string(output)), "GIT_TEMPLATE_DIR", "GIT_ALLOW_PROTOCOL") {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestControllerTemplatePreservesPerResourceConnectorsAndMetrics(t *testing.T) {
	source := controllerTemplateWithManagedMetricRecorder(templates.ControllerTemplate)
	for _, async := range []bool{false, true} {
		for _, route := range []string{"sdk", "framework", "cli"} {
			t.Run(fmt.Sprintf("%s/async=%t", route, async), func(t *testing.T) {
				vars := map[string]any{"Header": "", "GenStatement": "", "Imports": "", "Package": "resource", "CRD": map[string]string{"Kind": "Example"}, "TypePackageAlias": "v1alpha1.", "UseAsync": async, "UseTerraformPluginSDKClient": route == "sdk", "UseTerraformPluginFrameworkClient": route == "framework", "FeaturesPackageAlias": "features.", "ResourceType": "oci_example"}
				tmpl, err := template.New("controller").Parse(source)
				if err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				if err := tmpl.Execute(&out, vars); err != nil {
					t.Fatal(err)
				}
				got := out.String()
				if _, err := parser.ParseFile(token.NewFileSet(), "zz_controller.go", got, parser.AllErrors); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(got, "ctrl \"sigs.k8s.io/controller-runtime\"\n\n") {
					t.Fatal("missing separator between external and provider imports")
				}
				wantConnector := "tjcontroller.NewConnector("
				if route == "sdk" {
					wantConnector = "tjcontroller.NewTerraformPluginSDK"
					if async {
						wantConnector += "Async"
					}
					wantConnector += "Connector("
				}
				if route == "framework" {
					wantConnector = "tjcontroller.NewTerraformPluginFramework"
					if async {
						wantConnector += "Async"
					}
					wantConnector += "Connector("
				}
				if !strings.Contains(got, wantConnector) {
					t.Fatalf("missing %s", wantConnector)
				}
				if route == "cli" {
					if strings.Contains(got, "mgr.Add(metricRecorder)") || strings.Contains(got, "NewOperationTrackerFinalizer") || strings.Contains(got, "WithStatusUpdates(false)") {
						t.Fatal("CLI controller received in-process behavior")
					}
					if !strings.Contains(got, "terraform.NewWorkspaceFinalizer") {
						t.Fatal("missing CLI workspace finalizer")
					}
				} else {
					for _, want := range []string{"mgr.Add(metricRecorder)", "NewOperationTrackerFinalizer", "MetricRecorder(metricRecorder)"} {
						if !strings.Contains(got, want) {
							t.Fatalf("missing %s", want)
						}
					}
					if async && !strings.Contains(got, "WithStatusUpdates(false)") {
						t.Fatal("in-process callbacks changed")
					}
					if strings.Contains(got, "runtimeconnector") || strings.Contains(got, "ociclients") || strings.Contains(got, "o.WorkspaceStore") {
						t.Fatal("in-process connector depends on CLI workspace presence")
					}
				}
			})
		}
	}
}

func TestMainTemplateHasNoGlobalExecutionOverride(t *testing.T) {
	if strings.Contains(hack.MainTemplate, `Flag("terraform-cli"`) || strings.Contains(hack.MainTemplate, "TERRAFORM_CLI") {
		t.Fatal("global CLI override remains")
	}
	for _, want := range []string{"WithResourceConfiguration(provider.Resources)", "WithServiceAccountCredentials(runCtx, mgr.GetAPIReader(), tokenClient.CoreV1())"} {
		if !strings.Contains(hack.MainTemplate, want) {
			t.Fatalf("missing %s", want)
		}
	}
}
