/*
Copyright 2021 Upbound Inc.
*/

package main

import (
	"bytes"
	"fmt"
	"go/format"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"errors"

	"github.com/crossplane/upjet/v2/pkg/pipeline"
	"github.com/crossplane/upjet/v2/pkg/pipeline/templates"
	"github.com/oracle/provider-oci/config"
	"github.com/oracle/provider-oci/hack"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] == "" {
		panic("root directory is required to be given as argument")
	}
	if len(os.Args) > 2 && (os.Args[2] == "docs-cache-lock" || os.Args[2] == "docs-cache-read") {
		var err error
		if os.Args[2] == "docs-cache-lock" {
			err = runDocsCache(os.Args[3:])
		} else {
			err = runDocsCacheReader(os.Args[3:])
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	rootDir := os.Args[1]
	absRootDir, err := filepath.Abs(rootDir)
	if err != nil {
		panic(fmt.Sprintf("cannot calculate the absolute path with %s", rootDir))
	}
	if len(os.Args) > 2 && os.Args[2] == "child-tenancy-crds" {
		if err := configureChildTenancyCRDs(absRootDir); err != nil {
			panic(fmt.Sprintf("cannot configure ChildTenancy CRDs: %v", err))
		}
		return
	}
	templates.ControllerTemplate = controllerTemplateWithDatabaseRecovery(templates.ControllerTemplate)
	templates.ControllerTemplate = controllerTemplateWithChildTenancyPolicies(templates.ControllerTemplate)

	if len(os.Args) > 2 && os.Args[2] == "runtime-schemes" {
		if err := generateServiceAPISchemePackages(absRootDir); err != nil {
			panic(fmt.Sprintf("cannot generate service-scoped API schemes: %v", err))
		}
		if err := configureDevOpsEnvironments(absRootDir); err != nil {
			panic(err)
		}
		return
	}
	templates.ControllerTemplate = controllerTemplateWithManagedMetricRecorder(templates.ControllerTemplate)
	templates.ControllerTemplate = controllerTemplateWithDevOpsEnvironments(templates.ControllerTemplate)
	pipeline.Run(config.GetProviderForGeneration(), config.GetProviderNamespacedForGeneration(), absRootDir)
	if err := generateServiceControllerSetupPackages(absRootDir); err != nil {
		panic(fmt.Sprintf("cannot generate service-scoped controller setup packages: %v", err))
	}
	if err := generateRuntimeTerraformResourceManifest(absRootDir); err != nil {
		panic(fmt.Sprintf("cannot generate runtime Terraform resource manifest: %v", err))
	}
	if err := generateProviderConfigMain(absRootDir); err != nil {
		panic(fmt.Sprintf("cannot generate lightweight ProviderConfig main: %v", err))
	}
	if err := configureDNSExamples(absRootDir); err != nil {
		panic(fmt.Sprintf("cannot configure DNS examples: %v", err))
	}
}

var managedResourceReferencePattern = regexp.MustCompile(`GetManagedResource\("([^"]+)", "([^"]+)"`)

type apiPackage struct {
	scope   string
	service string
	version string
}

func generateServiceAPISchemePackages(rootDir string) error {
	setupFiles, err := filepath.Glob(filepath.Join(rootDir, "internal", "controller", "cluster", "zz_*_setup.go"))
	if err != nil {
		return fmt.Errorf("cannot find generated service setup files: %w", err)
	}
	for _, setupFile := range setupFiles {
		service := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(setupFile), "zz_"), "_setup.go")
		if service == "config" || service == "monolith" {
			continue
		}

		packages := map[apiPackage]struct{}{
			{scope: "cluster", service: service, version: "v1alpha1"}:    {},
			{scope: "namespaced", service: service, version: "v1alpha1"}: {},
			{scope: "cluster", version: "v1beta1"}:                       {},
			{scope: "namespaced", version: "v1beta1"}:                    {},
		}
		for _, scope := range []string{"cluster", "namespaced"} {
			resolverPath := filepath.Join(rootDir, "apis", scope, service, "v1alpha1", "zz_generated.resolvers.go")
			content, err := os.ReadFile(resolverPath)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("cannot read %s resolver references: %w", service, err)
			}
			for _, match := range managedResourceReferencePattern.FindAllSubmatch(content, -1) {
				pkg, err := apiPackageForGroup(string(match[1]), string(match[2]))
				if err != nil {
					return fmt.Errorf("cannot map %s API reference in %s: %w", match[1], resolverPath, err)
				}
				packages[pkg] = struct{}{}
			}
		}
		if err := writeServiceAPIScheme(rootDir, service, packages); err != nil {
			return err
		}
	}
	return nil
}

func apiPackageForGroup(group, version string) (apiPackage, error) {
	const (
		clusterSuffix    = ".oci.upbound.io"
		namespacedSuffix = ".oci.m.upbound.io"
	)
	scope := "cluster"
	suffix := clusterSuffix
	if strings.HasSuffix(group, namespacedSuffix) {
		scope, suffix = "namespaced", namespacedSuffix
	} else if !strings.HasSuffix(group, clusterSuffix) {
		return apiPackage{}, fmt.Errorf("unsupported API group %q", group)
	}
	service := strings.TrimSuffix(group, suffix)
	if service == "" || strings.Contains(service, ".") {
		return apiPackage{}, fmt.Errorf("cannot determine service from API group %q", group)
	}
	return apiPackage{scope: scope, service: service, version: version}, nil
}

func writeServiceAPIScheme(rootDir, service string, packages map[apiPackage]struct{}) error {
	ordered := make([]apiPackage, 0, len(packages))
	for pkg := range packages {
		apiDir := filepath.Join(rootDir, "apis", pkg.scope)
		if pkg.service != "" {
			apiDir = filepath.Join(apiDir, pkg.service)
		}
		if _, err := os.Stat(filepath.Join(apiDir, pkg.version)); err != nil {
			return fmt.Errorf("cannot find referenced API package for %s: %w", service, err)
		}
		ordered = append(ordered, pkg)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].scope != ordered[j].scope {
			return ordered[i].scope < ordered[j].scope
		}
		if ordered[i].service != ordered[j].service {
			return ordered[i].service < ordered[j].service
		}
		return ordered[i].version < ordered[j].version
	})

	var output strings.Builder
	output.WriteString("// Code generated by provider-oci. DO NOT EDIT.\n\npackage scheme\n\nimport (\n")
	output.WriteString("\t\"k8s.io/apimachinery/pkg/runtime\"\n")
	for i, pkg := range ordered {
		path := fmt.Sprintf("github.com/oracle/provider-oci/apis/%s", pkg.scope)
		if pkg.service != "" {
			path += "/" + pkg.service
		}
		fmt.Fprintf(&output, "\tapi%d %q\n", i, path+"/"+pkg.version)
	}
	output.WriteString(")\n\n// AddToSchemes registers only the API types needed by this service runtime.\n")
	output.WriteString("var AddToSchemes = runtime.SchemeBuilder{\n")
	for i := range ordered {
		fmt.Fprintf(&output, "\tapi%d.SchemeBuilder.AddToScheme,\n", i)
	}
	output.WriteString("}\n")

	formatted, err := format.Source([]byte(output.String()))
	if err != nil {
		return fmt.Errorf("cannot format %s API scheme: %w", service, err)
	}
	targetDir := filepath.Join(rootDir, "internal", "apis", "runtime", service)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("cannot create %s API scheme directory: %w", service, err)
	}
	return os.WriteFile(filepath.Join(targetDir, "zz_scheme.go"), formatted, 0o644)
}

// generateServiceControllerSetupPackages copies each generated service setup
// file into a package dedicated to that service. Importing the generated root
// controller package pulls every service controller into every provider binary,
// even when only one Setup_<service> function is called.
func generateServiceControllerSetupPackages(rootDir string) error {
	for _, scope := range []string{"cluster", "namespaced"} {
		controllerRoot := filepath.Join(rootDir, "internal", "controller", scope)
		matches, err := filepath.Glob(filepath.Join(controllerRoot, "zz_*_setup.go"))
		if err != nil {
			return fmt.Errorf("cannot find %s service setup files: %w", scope, err)
		}
		if len(matches) == 0 {
			return fmt.Errorf("no %s service setup files found under %s", scope, controllerRoot)
		}

		for _, sourcePath := range matches {
			name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(sourcePath), "zz_"), "_setup.go")
			if name == "" {
				return fmt.Errorf("cannot determine service name from %s", sourcePath)
			}
			// The family provider has a dedicated lightweight main.
			if name == "config" {
				continue
			}
			targetDir := filepath.Join(controllerRoot, name)
			if name == "monolith" {
				if err := os.MkdirAll(targetDir, 0o755); err != nil {
					return fmt.Errorf("cannot create generated %s monolith controller directory: %w", scope, err)
				}
			}
			info, err := os.Stat(targetDir)
			if err != nil {
				return fmt.Errorf("cannot find generated %s controller directory for service %q: %w", scope, name, err)
			}
			if !info.IsDir() {
				return fmt.Errorf("generated %s controller path for service %q is not a directory", scope, name)
			}

			content, err := os.ReadFile(sourcePath)
			if err != nil {
				return fmt.Errorf("cannot read %s: %w", sourcePath, err)
			}
			if err := os.WriteFile(filepath.Join(targetDir, "zz_setup.go"), content, 0o644); err != nil {
				return fmt.Errorf("cannot write %s service setup package: %w", scope, err)
			}
		}
	}
	return nil
}

var terraformRuntimeResourcePattern = regexp.MustCompile(`o\.Provider\.Resources\["([^"]+)"\]`)

func generateRuntimeTerraformResourceManifest(rootDir string) error {
	controllerRoot := filepath.Join(rootDir, "internal", "controller", "cluster")
	resourcesByService := map[string]map[string]struct{}{}
	allResources := map[string]struct{}{}
	err := filepath.WalkDir(controllerRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Name() != "zz_controller.go" {
			return nil
		}

		relativePath, err := filepath.Rel(controllerRoot, path)
		if err != nil {
			return err
		}
		parts := strings.Split(relativePath, string(filepath.Separator))
		if len(parts) < 3 {
			return fmt.Errorf("cannot determine provider service from controller path %s", path)
		}
		service := parts[0]

		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		matches := terraformRuntimeResourcePattern.FindAllSubmatch(content, -1)
		if len(matches) != 1 {
			return fmt.Errorf("%s contains %d Terraform provider resource lookups, want 1", path, len(matches))
		}
		resourceName := string(matches[0][1])
		if resourcesByService[service] == nil {
			resourcesByService[service] = map[string]struct{}{}
		}
		resourcesByService[service][resourceName] = struct{}{}
		allResources[resourceName] = struct{}{}
		return nil
	})
	if err != nil {
		return err
	}
	if len(resourcesByService) == 0 {
		return fmt.Errorf("no generated Terraform resource controllers found under %s", controllerRoot)
	}
	if err := validateNamespacedRuntimeTerraformResources(rootDir, resourcesByService); err != nil {
		return err
	}
	resourcesByService["monolith"] = allResources

	services := make([]string, 0, len(resourcesByService))
	for service := range resourcesByService {
		services = append(services, service)
	}
	sort.Strings(services)

	var output strings.Builder
	output.WriteString("// Code generated by provider-oci. DO NOT EDIT.\n\npackage config\n\n")
	output.WriteString("// runtimeTerraformResources maps generated provider service processes to the\n")
	output.WriteString("// Terraform resources whose controllers they run.\n")
	output.WriteString("var runtimeTerraformResources = map[string][]string{\n")
	for _, service := range services {
		resources := make([]string, 0, len(resourcesByService[service]))
		for resourceName := range resourcesByService[service] {
			resources = append(resources, resourceName)
		}
		sort.Strings(resources)
		fmt.Fprintf(&output, "\t%q: {\n", service)
		for _, resourceName := range resources {
			fmt.Fprintf(&output, "\t\t%q,\n", resourceName)
		}
		output.WriteString("\t},\n")
	}
	output.WriteString("}\n")

	formatted, err := format.Source([]byte(output.String()))
	if err != nil {
		return fmt.Errorf("cannot format runtime Terraform resource manifest: %w", err)
	}
	return os.WriteFile(filepath.Join(rootDir, "config", "runtime_resources_generated.go"), formatted, 0o644)
}

func validateNamespacedRuntimeTerraformResources(rootDir string, clusterResources map[string]map[string]struct{}) error {
	controllerRoot := filepath.Join(rootDir, "internal", "controller", "namespaced")
	namespacedResources := map[string]map[string]struct{}{}
	err := filepath.WalkDir(controllerRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Name() != "zz_controller.go" {
			return nil
		}

		relativePath, err := filepath.Rel(controllerRoot, path)
		if err != nil {
			return err
		}
		parts := strings.Split(relativePath, string(filepath.Separator))
		if len(parts) < 3 {
			return fmt.Errorf("cannot determine provider service from controller path %s", path)
		}
		service := parts[0]
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		matches := terraformRuntimeResourcePattern.FindAllSubmatch(content, -1)
		if len(matches) != 1 {
			return fmt.Errorf("%s contains %d Terraform provider resource lookups, want 1", path, len(matches))
		}
		if namespacedResources[service] == nil {
			namespacedResources[service] = map[string]struct{}{}
		}
		namespacedResources[service][string(matches[0][1])] = struct{}{}
		return nil
	})
	if err != nil {
		return err
	}

	for service, resources := range clusterResources {
		namespaced := namespacedResources[service]
		if len(namespaced) != len(resources) {
			return fmt.Errorf("service %q has %d cluster-scoped and %d namespaced Terraform resource controllers", service, len(resources), len(namespaced))
		}
		for resourceName := range resources {
			if _, ok := namespaced[resourceName]; !ok {
				return fmt.Errorf("service %q Terraform resource %q has no matching namespaced controller", service, resourceName)
			}
		}
		delete(namespacedResources, service)
	}
	if len(namespacedResources) != 0 {
		return fmt.Errorf("namespaced Terraform controller services have no cluster-scoped counterpart: %v", namespacedResources)
	}
	return nil
}

func generateProviderConfigMain(rootDir string) error {
	formatted, err := format.Source([]byte(hack.ConfigMainTemplate))
	if err != nil {
		return fmt.Errorf("cannot format lightweight ProviderConfig main: %w", err)
	}
	return os.WriteFile(filepath.Join(rootDir, "cmd", "provider", "config", "zz_main.go"), formatted, 0o644)
}

const childTenancyRetention = "Deleting this managed resource retains the child tenancy in OCI."

// Both ChildTenancy controllers must honor their CRDs' retention policies when
// the provider-wide management policies flag is disabled.
func controllerTemplateWithChildTenancyPolicies(t string) string {
	const childTenancy = "{{ if eq .ResourceType \"oci_tenantmanagercontrolplane_child_tenancy\" }}"
	const flag = "o.Features.Enabled({{ .FeaturesPackageAlias }}EnableBetaManagementPolicies)"
	const appendOption = "opts = append(opts, managed.WithManagementPolicies())"
	const flagBlock = "if " + flag + " {\n\t\t" + appendOption + "\n\t}"
	const sdkPolicy = "WithTerraformPluginSDKAsyncManagementPolicies(" + flag + ")"
	if strings.Count(t, flagBlock) != 1 || strings.Count(t, sdkPolicy) != 1 {
		panic("unexpected Upjet management policies template")
	}
	t = strings.Replace(t, flagBlock, childTenancy+appendOption+"{{ else }}"+flagBlock+"{{ end }}", 1)
	return strings.Replace(t, sdkPolicy,
		"WithTerraformPluginSDKAsyncManagementPolicies("+childTenancy+"true{{ else }}"+flag+"{{ end }})", 1)
}

// ChildTenancy embeds Crossplane's common spec types. Apply its defaults and
// validation after controller-gen so the shared types and other CRDs are intact.
func configureChildTenancyCRDs(rootDir string) error {
	for _, scope := range []struct {
		group  string
		legacy bool
	}{
		{group: "tenantmanagercontrolplane.oci.upbound.io", legacy: true},
		{group: "tenantmanagercontrolplane.oci.m.upbound.io"},
	} {
		path := filepath.Join(rootDir, "package", "crds", scope.group+"_childtenancies.yaml")
		if err := configureChildTenancyCRD(path, scope.legacy); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}

func configureChildTenancyCRD(path string, legacy bool) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var manifest map[string]any
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return err
	}

	versions, found, err := unstructured.NestedSlice(manifest, "spec", "versions")
	if err != nil || !found || len(versions) == 0 {
		return fmt.Errorf("expected versioned ChildTenancy schemas: %v", err)
	}
	for _, value := range versions {
		version, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("expected a ChildTenancy version, got %T", value)
		}
		path := []string{"schema", "openAPIV3Schema", "properties", "spec", "properties"}
		properties, found, err := unstructured.NestedMap(version, path...)
		if err != nil || !found {
			return fmt.Errorf("expected ChildTenancy spec properties: %v", err)
		}
		if err := configureChildTenancyPolicies(properties, legacy); err != nil {
			return err
		}
		// Crossplane's additional creation policies also require create inputs.
		rulesPath := []string{"schema", "openAPIV3Schema", "properties", "spec", "x-kubernetes-validations"}
		rules, found, err := unstructured.NestedSlice(version, rulesPath...)
		if err != nil || !found {
			return fmt.Errorf("expected ChildTenancy validation rules: %v", err)
		}
		for _, value := range rules {
			rule := value.(map[string]any)
			expression := rule["rule"].(string)
			if strings.Contains(expression, "'MustCreate' in self.managementPolicies") {
				continue
			}
			rule["rule"] = strings.ReplaceAll(expression, "'Create' in self.managementPolicies", "'Create' in self.managementPolicies || 'MustCreate' in self.managementPolicies || 'Orphan' in self.managementPolicies")
		}
		if err := unstructured.SetNestedSlice(version, rules, rulesPath...); err != nil {
			return err
		}
		if err := unstructured.SetNestedMap(version, properties, path...); err != nil {
			return err
		}
	}
	if err := unstructured.SetNestedSlice(manifest, versions, "spec", "versions"); err != nil {
		return err
	}
	data, err = yaml.Marshal(manifest)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append([]byte("---\n"), data...), 0o644)
}

func configureChildTenancyPolicies(properties map[string]any, legacy bool) error {
	management, ok := properties["managementPolicies"].(map[string]any)
	if !ok {
		return fmt.Errorf("expected a managementPolicies schema")
	}
	items, ok := management["items"].(map[string]any)
	if !ok {
		return fmt.Errorf("expected managementPolicies items")
	}
	actions, ok := items["enum"].([]any)
	if !ok {
		return fmt.Errorf("expected managementPolicies actions")
	}
	items["enum"] = slices.DeleteFunc(actions, func(action any) bool {
		return action == "Delete" || action == "*"
	})
	management["default"] = []any{"Observe", "Create"}
	management["description"] = "The actions Crossplane may take for the child tenancy. " + childTenancyRetention

	if legacy {
		deletion, ok := properties["deletionPolicy"].(map[string]any)
		if !ok {
			return fmt.Errorf("expected a deletionPolicy schema")
		}
		deletion["default"] = "Orphan"
		deletion["enum"] = []any{"Orphan"}
		deletion["description"] = childTenancyRetention
	}
	return nil
}

// Limit the partial-state workaround to the Distributed Database SDK controllers.
func controllerTemplateWithDatabaseRecovery(t string) string {
	const constructor = "tjcontroller.NewTerraformPluginSDKAsyncConnector(mgr.GetClient(), "
	const imports = "{{ .Imports }}"
	const policies = "tjcontroller.WithTerraformPluginSDKAsyncManagementPolicies(o.Features.Enabled({{ .FeaturesPackageAlias }}EnableBetaManagementPolicies))"
	const initializer = "var initializers managed.InitializerChain"
	if strings.Count(t, constructor) != 1 || strings.Count(t, imports) != 1 || strings.Count(t, policies) != 1 || strings.Count(t, initializer) != 1 {
		panic("unexpected Upjet async SDK constructor")
	}
	// Checkpoint action resources and the main database resources that run actions.
	var condition strings.Builder
	condition.WriteString("{{ if or")
	for _, name := range config.DatabaseRecoveryResourceNames() {
		fmt.Fprintf(&condition, " (eq .ResourceType %q)", name)
	}
	condition.WriteString(" }}")
	resource := condition.String()
	t = strings.Replace(t, imports, resource+`ociclients "github.com/oracle/provider-oci/internal/clients"`+"{{ end }}\n\t{{ .Imports }}", 1)
	t = strings.Replace(t, initializer, initializer+resource+"\n\tinitializers = append(initializers, ociclients.NewDatabaseCreateRecoveryInitializer(mgr.GetClient(), mgr.GetAPIReader(), o.SetupFn, o.Features.Enabled(features.EnableBetaManagementPolicies))){{ end }}", 1)
	const finalizer = "tjcontroller.NewOperationTrackerFinalizer(o.OperationTrackerStore, xpresource.NewAPIFinalizer(mgr.GetClient(), managed.FinalizerName))"
	if strings.Count(t, finalizer) != 1 {
		panic("unexpected Upjet operation tracker finalizer")
	}
	t = strings.Replace(t, finalizer, resource+"ociclients.NewDatabaseRecoveryFinalizer(mgr.GetClient(), mgr.GetAPIReader(), o.Features.Enabled(features.EnableBetaManagementPolicies), "+finalizer+"){{ else }}"+finalizer+"{{ end }}", 1)
	t = strings.Replace(t, policies, resource+"{{ else }}"+policies+"{{ end }}", 1)
	return strings.Replace(t, constructor, resource+"ociclients.NewCheckpointingSDKConnector(mgr.GetClient(), mgr.GetAPIReader(), o.Features.Enabled(features.EnableBetaManagementPolicies), {{ else }}"+constructor+"{{ end }}", 1)
}

// Keep the generated scope-specific lookup and reference policies, but run
// the NSG loops only on the copy passed to Terraform. Crossplane
// persists changes made by ResolveReferences, including entire atomic lists.
func configureDevOpsEnvironments(root string) error {
	loops := regexp.MustCompile(`(?ms)^\tfor \w+ := 0; [^\n]+len\(mg\.Spec\.(?:For|Init)Provider\.NetworkChannel\);[^\n]+\n.*?^\t}\n`)
	for _, scope := range []string{"cluster", "namespaced"} {
		dir := filepath.Join(root, "apis", scope, "devops", "v1alpha1")
		path := filepath.Join(dir, "zz_generated.resolvers.go")
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		before, rest, ok := strings.Cut(string(data), "func (mg *DeployEnvironment) ResolveReferences(")
		body, after, end := strings.Cut(rest, "\n}")
		setup, _, found := strings.Cut(body, "\n\t{")
		var nsgLoops []string
		for _, loop := range loops.FindAllString(body, -1) {
			if !strings.Contains(loop, ".NsgIdsRefs = mrsp.ResolvedReferences") {
				continue
			}
			if strings.Contains(loop, ".SubnetID") {
				return fmt.Errorf("unexpected combined subnet and NSG resolver in %s", path)
			}
			body = strings.Replace(body, loop, "", 1)
			channel := regexp.MustCompile(`(mg\.Spec\.\w+\.NetworkChannel\[\w+\])\.NsgIdsRefs =`).FindStringSubmatch(loop)
			if len(channel) != 2 || !strings.Contains(loop, "\n\t\t{") {
				return fmt.Errorf("unexpected NSG lookup in %s", path)
			}
			other := "InitProvider"
			if strings.Contains(channel[1], ".InitProvider.") {
				other = "ForProvider"
			}
			guard := fmt.Sprintf(`
                ch := &%s
                if len(ch.NsgIdsRefs) == 0 && ch.NsgIdsSelector == nil {
                    continue
                }
                if len(ch.NsgIds) > 0 || (len(ch.NsgIdsRefs) > 0 && ch.NsgIdsSelector != nil) {
                    return errors.New("specify only one of nsgIds, nsgIdsRefs or nsgIdsSelector")
                }
                for _, other := range mg.Spec.%s.NetworkChannel {
                    if len(other.NsgIds) > 0 || len(other.NsgIdsRefs) > 0 || other.NsgIdsSelector != nil {
                        return errors.New("specify NSGs in only one of forProvider or initProvider when using references or selectors")
                    }
                }
`, channel[1], other)
			nsgLoops = append(nsgLoops, strings.Replace(loop, "\n\t\t{", "\n"+guard+"{", 1))
		}
		multi := regexp.MustCompile("(?m)^\\tvar mrsp .+\\n")
		single := regexp.MustCompile("(?m)^\\tvar rsp .+\\n")
		if !ok || !end || !found || len(nsgLoops) != 2 {
			return fmt.Errorf("unexpected DeployEnvironment resolver in %s", path)
		}
		source := before + "func (mg *DeployEnvironment) ResolveReferences(" + multi.ReplaceAllString(body, "") + "\n}\n\n" +
			"// ResolveEnvironmentNSGs resolves NSG references on a Terraform input copy.\n" +
			"func (mg *DeployEnvironment) ResolveEnvironmentNSGs(" + single.ReplaceAllString(setup, "") + "\n" + strings.Join(nsgLoops, "") + "\treturn nil\n}" + after
		formatted, err := format.Source([]byte(source))
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, formatted, 0644); err != nil {
			return err
		}

		path = filepath.Join(dir, "zz_deployenvironment_terraformed.go")
		data, err = os.ReadFile(path)
		if err != nil {
			return err
		}
		const anchor = "\topts := []resource.GenericLateInitializerOption"
		if strings.Count(string(data), anchor) != 1 {
			return fmt.Errorf("unexpected DeployEnvironment late initializer in %s", path)
		}
		const guard = `	// Do not copy resolved initProvider NSGs back into forProvider.
	for _, channel := range tr.Spec.InitProvider.NetworkChannel {
		if len(channel.NsgIdsRefs) > 0 || channel.NsgIdsSelector != nil {
			params.NetworkChannel = nil
			break
		}
	}
`
		if err := os.WriteFile(path, bytes.Replace(data, []byte(anchor), []byte(guard+anchor), 1), 0644); err != nil {
			return err
		}
	}
	return nil
}

func controllerTemplateWithDevOpsEnvironments(t string) string {
	const resource = `{{ if eq .ResourceType "oci_devops_deploy_environment" }}`
	const connector = "managed.WithExternalConnecter("
	const imports = "{{ .Imports }}"
	if strings.Count(t, connector) != 1 || strings.Count(t, imports) != 1 {
		panic("unexpected Upjet controller template")
	}
	t = strings.Replace(t, imports, resource+`ocicontroller "github.com/oracle/provider-oci/internal/controller"`+"\n\t{{ end }}"+imports, 1)
	return strings.Replace(t, connector, resource+"ocicontroller.WithDevOpsEnvironmentConnector(mgr.GetClient(), {{ else }}"+connector+"{{ end }}", 1)
}

// The VCN already owns a resolver. Its Terraform data source has no managed
// Crossplane Resolver that an example selector could find.
func configureDNSExamples(root string) error {
	for _, scope := range []string{"cluster", "namespaced"} {
		for _, kind := range []string{"resolver", "resolverendpoint"} {
			path := filepath.Join(root, "examples-generated", scope, "dns", "v1alpha1", kind+".yaml")
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			decoder := yamlutil.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
			var output bytes.Buffer
			documents := 0
			for {
				var example map[string]any
				if err := decoder.Decode(&example); err == io.EOF {
					break
				} else if err != nil {
					return err
				}
				if len(example) == 0 {
					continue
				}
				kind, _ := example["kind"].(string)
				if kind == "Resolver" || kind == "ResolverEndpoint" {
					spec, ok := example["spec"].(map[string]any)
					if !ok {
						return fmt.Errorf("missing spec in %s", path)
					}
					parameters, ok := spec["forProvider"].(map[string]any)
					if !ok {
						return fmt.Errorf("missing forProvider in %s", path)
					}
					delete(parameters, "resolverIdSelector")
					delete(parameters, "resolverIdRef")
					parameters["resolverId"] = "${var.existing_vcn_resolver_ocid}"
				}

				encoded, err := yaml.Marshal(example)
				if err != nil {
					return err
				}
				if documents > 0 {
					output.WriteString("---\n")
				}
				output.Write(encoded)
				documents++
			}
			if documents == 0 {
				return fmt.Errorf("no DNS examples in %s", path)
			}
			if err := os.WriteFile(path, output.Bytes(), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

// controllerTemplateWithManagedMetricRecorder makes each Terraform in-process
// metric recorder a controller-runtime Runnable. Upjet's v2.2.0 template
// constructs the recorder inline, so its delete-event cleanup loop is never
// started and metric series for deleted managed resources remain retained.
func controllerTemplateWithManagedMetricRecorder(t string) string {
	const constructor = `metrics.NewMetricRecorder({{ .TypePackageAlias }}{{ .CRD.Kind }}_GroupVersionKind, mgr, o.PollInterval)`
	if got := strings.Count(t, constructor); got != 4 {
		panic(fmt.Sprintf("unexpected Upjet controller template: found %d metric recorder constructors, want 4", got))
	}

	const optsAnchor = `{{- end}}
	opts := []managed.ReconcilerOption{`
	const managedRecorder = `{{- end}}
	{{- if or .UseTerraformPluginSDKClient .UseTerraformPluginFrameworkClient }}
	metricRecorder := metrics.NewMetricRecorder({{ .TypePackageAlias }}{{ .CRD.Kind }}_GroupVersionKind, mgr, o.PollInterval)
	if err := mgr.Add(metricRecorder); err != nil {
		return errors.Wrap(err, "cannot register Terraform metric recorder")
	}
	{{- end}}
	opts := []managed.ReconcilerOption{`
	if got := strings.Count(t, optsAnchor); got != 1 {
		panic(fmt.Sprintf("unexpected Upjet controller template: found %d reconciler option anchors, want 1", got))
	}

	t = strings.ReplaceAll(t, constructor, "metricRecorder")
	return strings.Replace(t, optsAnchor, managedRecorder, 1)
}

// Share the same locked open-file description with the shell and its workers.
// Killing the generator must not unlock a Git process that is still running.
// Never unlink the lock file: replacing its inode permits concurrent owners.
func runDocsCache(args []string) error {
	if len(args) != 4 {
		return fmt.Errorf("docs-cache-lock requires cache, repository, release, and docs path")
	}
	command := exec.Command("bash", append([]string{"-eu", "-o", "pipefail", "-c", os.Getenv("OCI_PULL_DOCS_SCRIPT"), "--"}, args...)...)
	return runWithDocsCacheLock(args[0], unix.LOCK_EX, command)
}

func runWithDocsCacheLock(cache string, mode int, command *exec.Cmd) error {
	if err := os.MkdirAll(filepath.Dir(cache), 0755); err != nil {
		return err
	}
	lock, err := os.OpenFile(cache+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	// Close our reference, rather than explicitly unlocking the shared description.
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), mode|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return fmt.Errorf("docs cache is in use: %s", cache)
		}
		return err
	}
	command.ExtraFiles = []*os.File{lock}
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	return command.Run()
}

// Verify the tagged inputs while holding the lock through the scrape.
func runDocsCacheReader(args []string) error {
	if len(args) < 5 || args[0] == "" || args[1] == "" || args[2] == "" || args[2] == "v" {
		return fmt.Errorf("docs-cache-read requires a cache directory, repository, release, docs path, and command")
	}
	docsPath := filepath.Clean(args[3])
	if !filepath.IsLocal(docsPath) || docsPath == "." {
		return fmt.Errorf("docs-cache-read requires a docs path within the cache")
	}
	const script = `
cache=$1
repository=$2
release=$3
docs_path=$4
shift 4
cache_root=$(cd "$cache" && pwd -P)
git_root=$(git -C "$cache" rev-parse --show-toplevel)
git_root=$(cd "$git_root" && pwd -P)
if [[ "$cache_root" != "$git_root" ]]; then
    printf 'Docs cache is not its own Git checkout: %s\n' "$cache" >&2
    exit 1
fi
origin=$(git -C "$cache" config --get remote.origin.url)
head=$(git -C "$cache" rev-parse HEAD)
expected=$(git -C "$cache" rev-parse --verify "refs/tags/${release}^{commit}")
if [[ "$origin" != "$repository" || "$head" != "$expected" ]]; then
    printf 'Docs cache does not match the requested origin and release: %s\n' "$cache" >&2
    exit 1
fi
if [[ ! -d "$cache/$docs_path" ]]; then
    printf 'Docs input directory is missing: %s/%s\n' "$cache" "$docs_path" >&2
    exit 1
fi
docs_root=$(cd "$cache/$docs_path" && pwd -P)
if [[ "$docs_root" != "$cache_root/$docs_path" || "$(git -C "$cache" cat-file -t "$expected:$docs_path")" != tree ]]; then
    printf 'Docs input is not a tagged directory in the cache: %s/%s\n' "$cache" "$docs_path" >&2
    exit 1
fi
pathspec=":(top,literal)$docs_path"
# Require materialized regular files that Git compares with the working tree.
entries=$(git -C "$cache" ls-files -v --stage -- "$pathspec")
if [[ -z "$entries" ]] || grep -qvE '^H (100644|100755) ' <<< "$entries"; then
    printf 'Docs input contains unsupported or unmaterialized index entries: %s/%s\n' "$cache" "$docs_path" >&2
    exit 1
fi
# The scraper walks the filesystem, including files Git normally ignores.
changes=$(git -C "$cache" status --porcelain=v1 --untracked-files=all --ignored -- "$pathspec")
if [[ -n "$changes" ]]; then
    printf 'Docs input differs from the tagged checkout: %s/%s\n%s\n' "$cache" "$docs_path" "$changes" >&2
    exit 1
fi
exec "$@"
`
	commandArgs := []string{"-eu", "-o", "pipefail", "-c", script, "--", args[0], args[1], args[2], docsPath}
	command := exec.Command("bash", append(commandArgs, args[4:]...)...)
	// Scrapers also share an output file inside this checkout.
	return runWithDocsCacheLock(args[0], unix.LOCK_EX, command)
}
