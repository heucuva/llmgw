package cmd

import (
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Each entry drives two real doctor invocations. A registration alone cannot pass.
type doctorScenario struct {
	prepare func(*testing.T, *gateway.Config) []string
	input   string
	check   string
	status  string
	detail  string
}

type doctorContract struct {
	positive doctorScenario
	negative doctorScenario
}

func listenerGrantContract(group bool) doctorContract {
	scenario := func(limited bool, status string) doctorScenario {
		return doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				dir := t.TempDir()
				cfg.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock")}
				if err := cfg.APIKeys.Init(nil); err != nil {
					t.Fatal(err)
				}

				access := &gateway.ListenerAccess{
					Roles: map[string][]string{"writer": {"chat"}},
					Users: map[string][]string{"alice": {"role:writer"}},
				}
				if group {
					access.Groups = map[string][]string{"staff": {"role:writer"}}
					access.Users["alice"] = []string{"group:staff"}
				}

				if limited {
					access.Limits = map[string]gateway.ListenerLimit{"alice": {Requests: 1, Window: units.Duration(time.Minute)}}
				}

				cfg.ListenerAccess = access
				return []string{"--offline"}
			},
			check: "Inference limits", status: status,
		}
	}

	return doctorContract{positive: scenario(true, "pass"), negative: scenario(false, "warn")}
}

var doctorContracts = map[string]doctorContract{
	"setting listener_access.roles":  listenerGrantContract(false),
	"setting listener_access.groups": listenerGrantContract(true),
	"flag llmgw doctor --web": {
		positive: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				return []string{"--web", "--offline"}
			},
			check: "Workflows", status: "pass", detail: "validated",
		},
		negative: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				cfg.Runtime.WorkflowDirectory = filepath.Join(t.TempDir(), "missing")
				return []string{"--web", "--offline"}
			},
			check: "Workflow directory", status: "warn", detail: "Missing",
		},
	},
	"function suggest": {
		positive: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				cfg.Runtime.Quiet = new(true)
				return []string{"--offline"}
			},
			check: "Routing", status: "pass",
		},
		negative: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				cfg.Runtime.Quiet = new(false)
				return []string{"--offline"}
			},
			check: "Privacy", status: "sugg", detail: "logging",
		},
	},
	"flag llmgw doctor --suggestions": {
		positive: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				cfg.Runtime.Quiet = new(false)
				return []string{"--offline", "--fix", "--suggestions"}
			},
			input: "yes\n", check: "Repair", status: "pass", detail: "Backup:",
		},
		negative: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				cfg.Runtime.Quiet = new(false)
				return []string{"--offline", "--fix"}
			},
			input: "yes\n", check: "Privacy", status: "sugg", detail: "logging",
		},
	},
	"flag llmgw --env-file": {
		positive: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				t.Setenv("DOCTOR_FIXTURE_TOKEN", "")
				cfg.Models[0].KeyEnv = "DOCTOR_FIXTURE_TOKEN"
				path := filepath.Join(t.TempDir(), ".env")
				if err := os.WriteFile(path, []byte("DOCTOR_FIXTURE_TOKEN="+doctorCanary), 0600); err != nil {
					t.Fatal(err)
				}

				return []string{"--offline", "--env-file", path}
			},
			check: "Workflow backends", status: "pass", detail: "passed local checks",
		},
		negative: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				return []string{"--offline", "--env-file", filepath.Join(t.TempDir(), "missing")}
			},
			check: "Provider credentials", status: "fail", detail: "environment file",
		},
	},
	"flag llmgw doctor --interactive": {
		positive: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				cfg.Runtime.WorkflowDirectory = filepath.Join(t.TempDir(), "missing")
				return []string{"--interactive", "--offline"}
			},
			input: "yes\n", check: "Repair", status: "pass", detail: "Created",
		},
		negative: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				cfg.Runtime.WorkflowDirectory = filepath.Join(t.TempDir(), "missing-parent", "child")
				return []string{"--interactive", "--offline"}
			},
			input: "yes\n", check: "Workflow repair", status: "fail", detail: "parent",
		},
	},
	"setting runtime.workflow_directory": {
		positive: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				cfg.Runtime.WorkflowDirectory = t.TempDir()
				return []string{"--offline"}
			},
			check: "Workflows", status: "pass", detail: "validated",
		},
		negative: doctorScenario{
			prepare: func(t *testing.T, cfg *gateway.Config) []string {
				cfg.Runtime.WorkflowDirectory = filepath.Join(t.TempDir(), "missing")
				return []string{"--offline"}
			},
			check: "Workflow directory", status: "warn", detail: "Missing",
		},
	},
}

func (pair doctorContract) complete() bool {
	return pair.positive.prepare != nil && pair.positive.check != "" && pair.positive.status == "pass" &&
		pair.negative.prepare != nil && pair.negative.check != "" &&
		(pair.negative.status == "warn" || pair.negative.status == "fail" || pair.negative.status == "sugg")
}

func doctorSurface(root *cobra.Command, profile reflect.Type) map[string]bool {
	features := make(map[string]bool)
	var commands func(*cobra.Command)
	commands = func(cmd *cobra.Command) {
		features["command "+cmd.CommandPath()] = true
		cmd.LocalFlags().VisitAll(func(flag *pflag.Flag) {
			features["flag "+cmd.CommandPath()+" --"+flag.Name] = true
		})

		for _, sub := range cmd.Commands() {
			commands(sub)
		}
	}
	commands(root)

	// Follow wire names through maps, slices, pointers and embedded model settings.
	// Track only ancestors: the same policy can occur at several distinct paths.
	parents := make(map[reflect.Type]bool)
	var fields func(reflect.Type, string)
	fields = func(typ reflect.Type, prefix string) {
		if parents[typ] {
			return
		}

		parents[typ] = true
		defer delete(parents, typ)
		switch typ.Kind() {
		case reflect.Pointer, reflect.Array, reflect.Slice, reflect.Map:
			fields(typ.Elem(), prefix)

		case reflect.Struct:
			for i := range typ.NumField() {
				field := typ.Field(i)
				name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				if !field.IsExported() || name == "-" {
					continue
				}

				if name == "" && field.Anonymous {
					fields(field.Type, prefix)
					continue
				}

				if name == "" {
					name = field.Name
				}

				features["setting "+prefix+name] = true
				fields(field.Type, prefix+name+".")
			}
		}
	}
	fields(profile, "")
	return features
}

func doctorCodeFeatures(t *testing.T, features map[string]bool) {
	t.Helper()
	files, err := filepath.Glob("doctor*.go")
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}

		ast.Inspect(file, func(node ast.Node) bool {
			switch item := node.(type) {
			case *ast.FuncDecl:
				features["function "+item.Name.Name] = true

			case *ast.CallExpr:
				method, ok := item.Fun.(*ast.SelectorExpr)
				if !ok || len(item.Args) == 0 {
					break
				}

				switch method.Sel.Name {
				case "pass", "warn", "fail", "skip", "suggest":
					if literal, ok := item.Args[0].(*ast.BasicLit); ok {
						label, err := strconv.Unquote(literal.Value)
						if err != nil {
							t.Fatal(err)
						}

						features["check "+label] = true
					}
				}
			}

			return true
		})
	}
}

func missingDoctorContracts(features, baseline map[string]bool, contracts map[string]doctorContract) []string {
	var missing []string
	for feature := range features {
		if !baseline[feature] && !contracts[feature].complete() {
			missing = append(missing, feature)
		}
	}

	slices.Sort(missing)
	return missing
}

func TestDoctorContracts(t *testing.T) {
	features := doctorSurface(newRoot(), reflect.TypeFor[gateway.Config]())
	doctorCodeFeatures(t, features)
	raw, err := os.ReadFile(filepath.Join("testdata", "doctor-baseline.txt"))
	if err != nil {
		t.Fatal(err)
	}

	// Freeze the original exceptions, including on checkouts with CRLF conversion.
	const initial = "37880034a1056ca30e549e8ddb8ba0b2f85377f90d04c73771746c866d7be47b"
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if fmt.Sprintf("%x", sha256.Sum256([]byte(text))) != initial {
		t.Fatal("doctor-baseline.txt is frozen; add executable doctorContracts instead")
	}

	baseline := make(map[string]bool)
	for line := range strings.Lines(text) {
		baseline[strings.TrimSpace(line)] = true
	}

	for _, feature := range missingDoctorContracts(features, baseline, doctorContracts) {
		t.Errorf("%s: add positive and negative doctorContracts scenarios in doctor_contract_test.go; do not extend the baseline", feature)
	}

	for _, feature := range slices.Sorted(maps.Keys(doctorContracts)) {
		pair := doctorContracts[feature]
		if !features[feature] || !pair.complete() {
			t.Errorf("unknown or incomplete doctor contract for %q", feature)
			continue
		}

		run := func(name string, test doctorScenario) {
			t.Run(feature+"/"+name, func(t *testing.T) {
				cfg, path := doctorProfile(t)
				args := test.prepare(t, &cfg)
				if err := cfg.Save(path); err != nil {
					t.Fatal(err)
				}

				var report doctorReport
				if slices.Contains(args, "--web") {
					web := openTestDoctor(t, path, args...)
					report.Checks = web.step("state", "").Checks
					for _, finding := range report.Checks {
						if finding.Status == "fail" {
							report.Failed++
						}
					}

					web.finish(report.Failed > 0)
				} else {
					report = doctorJSON(t, path, strings.NewReader(test.input), args...)
				}

				wantFinding(t, report, test.check, test.status, test.detail)
				if test.status != "fail" && report.Failed != 0 {
					t.Fatalf("unexpected failures: %+v", report.Checks)
				}

				if name == "positive" {
					for _, item := range report.Checks {
						if item.Check == pair.negative.check && item.Status == pair.negative.status &&
							strings.Contains(item.Detail, pair.negative.detail) {
							t.Fatal("negative symptom is also present in the positive fixture")
						}
					}
				}
			})
		}
		run("positive", pair.positive)
		run("negative", pair.negative)
	}
}

func TestDoctorContractGate(t *testing.T) {
	type nested struct {
		Option bool `json:"option,omitempty"`
	}
	type future struct {
		gateway.Config
		Providers map[string][]*nested `json:"providers"`
		Ignored   bool                 `json:"-"`
	}
	root := newRoot()
	baseline := doctorSurface(root, reflect.TypeFor[gateway.Config]())
	cmd, _, err := root.Find([]string{"doctor"})
	if err != nil {
		t.Fatal(err)
	}

	cmd.AddCommand(&cobra.Command{Use: "future NAME"})
	cmd.Flags().Bool("future", false, "")
	features := doctorSurface(root, reflect.TypeFor[future]())
	want := []string{"command llmgw doctor future", "flag llmgw doctor --future", "setting providers", "setting providers.option"}
	example := doctorContracts["setting runtime.workflow_directory"]
	for _, pair := range []doctorContract{{}, {positive: example.positive}, {negative: example.negative}} {
		got := missingDoctorContracts(features, baseline, map[string]doctorContract{want[0]: pair})
		if !slices.Equal(got, want) {
			t.Fatalf("missing tests: got %v, want %v", got, want)
		}
	}

	if got := missingDoctorContracts(features, baseline, map[string]doctorContract{want[0]: example}); !slices.Equal(got, want[1:]) {
		t.Fatalf("one complete pair must not cover unrelated features: %v", got)
	}
}
