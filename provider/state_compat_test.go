package checkly

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "embed"

	"google.golang.org/protobuf/types/known/structpb"

	pfbridge "github.com/pulumi/pulumi-terraform-bridge/v3/pkg/pf/tfbridge"
	"github.com/pulumi/pulumi-terraform-bridge/v3/pkg/tfbridge"
	"github.com/pulumi/pulumi/sdk/v3/go/common/diag"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/tokens"
	pulumirpc "github.com/pulumi/pulumi/sdk/v3/proto/go"

	"github.com/checkly/pulumi-checkly/provider/pkg/version"
)

//go:embed cmd/pulumi-resource-checkly/schema.json
var testPackageSchema []byte

// stateCompatCase describes a resource as a stack created with pulumi-checkly v2.x stores it,
// and the program a user writes for the same resource after upgrading to v3.
type stateCompatCase struct {
	name         string
	resourceType string
	// v2Inputs are the inputs recorded in the v2.x state, with v2.x property names and shapes.
	v2Inputs map[string]any
	// v2Outputs are the properties the v2.x state holds in addition to its inputs.
	v2Outputs map[string]any
	// v3Inputs are the program inputs for the same resource on v3.
	v3Inputs map[string]any
	// wantNoChanges marks cases whose v2.x state holds every property, as v2.x stores it, so
	// that the matching v3 program must diff as unchanged. Other cases leave out computed
	// properties, which the plan then fills in.
	wantNoChanges bool
	// v3ShapeFrom, when set, names the Terraform resource whose v2.x state upgrade turns the
	// state into the shape v3 writes, at schema version 1. It approximates state that v3 has
	// already refreshed or updated.
	v3ShapeFrom string
	// wantReplacedProperty, when set, names the computed property that v3 recomputes to another
	// value than the one the v2.x state holds, which replaces the resource. Every other case
	// must upgrade without a replacement.
	wantReplacedProperty string
}

// rewrittenProperties are the properties that the v2.x state rewrites change. When the
// v2.x state holds one and the program sets the same value, a diff on it would mean the
// rewrite lost or changed the stored value.
var rewrittenProperties = []string{"alertSettings", "enforceAlertSettings", "environmentVariables"}

// TestStateCompatibility upgrades v2.x state of every resource that v3 still provides and
// diffs it against the matching v3 program. It runs offline: the provider is configured
// with dummy credentials and an API URL pointing at a local server that fails the test on
// any request.
func TestStateCompatibility(t *testing.T) {
	setTestVersion()
	for _, tc := range stateCompatCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			runStateCompatCase(t, tc)
		})
	}
}

// TestStateCompatibilityRefresh refreshes v2.x state of every resource, as `pulumi refresh`
// does. The local API server answers every read with 404 Not Found, which the provider
// reports as a deleted resource, so the test checks that the state is read without an error
// before the API is called.
func TestStateCompatibilityRefresh(t *testing.T) {
	setTestVersion()
	for _, tc := range stateCompatCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			srv := newTestProviderServer(t, func(w http.ResponseWriter, r *http.Request) {
				// Code bundles are read with a POST to the peek endpoint.
				isRead := r.Method == http.MethodGet ||
					(r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/peek-code-bundle"))
				if !isRead {
					t.Errorf("unexpected Checkly API request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				reads++
				w.WriteHeader(http.StatusNotFound)
			})
			urn := resource.NewURN("test", "statecompat", "", tokens.Type(tc.resourceType), tc.name)
			if _, err := srv.Read(context.Background(), &pulumirpc.ReadRequest{
				Id:         "1234",
				Urn:        string(urn),
				Type:       tc.resourceType,
				Name:       tc.name,
				Properties: marshal(t, tc.v2State()),
				Inputs:     marshal(t, tc.v2Inputs),
			}); err != nil {
				t.Fatalf("Read: %v", err)
			}
			if reads == 0 {
				t.Errorf("Read did not call the API")
			}
		})
	}
}

// TestStateCompatibilityDelete deletes v2.x state of every resource, as `pulumi destroy` or a
// replacement does right after the upgrade, before anything rewrites the state. The local API
// server accepts deletes only.
func TestStateCompatibilityDelete(t *testing.T) {
	setTestVersion()
	for _, tc := range stateCompatCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			if err := deleteV2State(t, Provider(), tc); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		})
	}
}

// TestStateCompatibilityDeleteNeedsTransform is the negative control of
// TestStateCompatibilityDelete: without the TransformFromState of a monitor, deleting its v2.x
// state fails, so the test above exercises the transform.
func TestStateCompatibilityDeleteNeedsTransform(t *testing.T) {
	setTestVersion()
	providerInfo := Provider()
	providerInfo.Resources["checkly_url_monitor"].TransformFromState = nil
	for _, tc := range stateCompatCases(t) {
		if tc.name != "UrlMonitor" {
			continue
		}
		err := deleteV2State(t, providerInfo, tc)
		if err == nil || !strings.Contains(err.Error(), `objectEncoder failed on property "alert_settings"`) {
			t.Fatalf("Delete without the transform returned %v, want an alert_settings encoding error", err)
		}
		return
	}
	t.Fatal("no UrlMonitor case")
}

// TestStateCompatibilityUpdate updates a monitor from its v2.x state, as the first `pulumi up`
// after the upgrade does when the program changes it, before anything rewrites the state.
func TestStateCompatibilityUpdate(t *testing.T) {
	setTestVersion()
	if err := updateV2State(t, Provider(), stateCompatCaseNamed(t, "UrlMonitor")); err != nil {
		t.Fatalf("Update: %v", err)
	}
}

// TestStateCompatibilityUpdateNeedsTransform is the negative control of
// TestStateCompatibilityUpdate.
func TestStateCompatibilityUpdateNeedsTransform(t *testing.T) {
	setTestVersion()
	providerInfo := Provider()
	providerInfo.Resources["checkly_url_monitor"].TransformFromState = nil
	err := updateV2State(t, providerInfo, stateCompatCaseNamed(t, "UrlMonitor"))
	if err == nil || !strings.Contains(err.Error(), `objectEncoder failed on property "alert_settings"`) {
		t.Fatalf("Update without the transform returned %v, want an alert_settings encoding error", err)
	}
}

// updateV2State updates the v2.x state of tc to its v3 inputs. The local API server accepts
// the update and returns the monitor it was sent.
func updateV2State(t *testing.T, providerInfo tfbridge.ProviderInfo, tc stateCompatCase) error {
	t.Helper()
	updates := 0
	srv := newTestProviderServerWithInfo(t, providerInfo, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("unexpected Checkly API request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		updates++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decoding the update: %v", err)
		}
		body["id"] = "1234"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	})
	ctx := context.Background()
	urn := resource.NewURN("test", "statecompat", "", tokens.Type(tc.resourceType), tc.name)
	check, err := srv.Check(ctx, &pulumirpc.CheckRequest{
		Urn:        string(urn),
		Type:       tc.resourceType,
		Name:       tc.name,
		Olds:       marshal(t, tc.v2Inputs),
		News:       marshal(t, tc.v3Inputs),
		RandomSeed: []byte("statecompat"),
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	_, err = srv.Update(ctx, &pulumirpc.UpdateRequest{
		Id:            "1234",
		Urn:           string(urn),
		Type:          tc.resourceType,
		Name:          tc.name,
		Olds:          marshal(t, tc.v2State()),
		News:          check.GetInputs(),
		OldInputs:     marshal(t, tc.v2Inputs),
		IgnoreChanges: []string{"alertSettings"},
	})
	if err == nil && updates == 0 {
		t.Errorf("Update did not call the API")
	}
	return err
}

// TestDiffOfStoredV2InputsFails pins a limitation that the "Upgrade procedure" in README.md
// documents: `pulumi refresh --run-program` before the first `pulumi up` diffs the refreshed
// state against the inputs that v2.x stored, with `__defaults` entries and list-shaped alert
// settings. The bridge passes those new inputs to the provider untransformed, so the Diff
// fails. If this test starts failing after a bridge upgrade, the bridge transforms such inputs
// now: revisit the README rule and remove it if `refresh --run-program` works.
func TestDiffOfStoredV2InputsFails(t *testing.T) {
	setTestVersion()
	tc := stateCompatCaseNamed(t, "UrlMonitor")
	srv := newTestProviderServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Checkly API request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})

	// The inputs as v2.x stored them, with the __defaults entries its Check added.
	storedInputs := resource.NewPropertyMapFromMap(map[string]any{
		"__defaults": []any{},
		"name":       "url",
		"activated":  true,
		"frequency":  10,
		"locations":  []any{"eu-west-1"},
		"request":    map[string]any{"__defaults": []any{}, "url": "https://example.com"},
		"alertSettings": map[string]any{
			"__defaults":          []any{},
			"escalationType":      "RUN_BASED",
			"reminders":           []any{map[string]any{"__defaults": []any{}, "amount": 0, "interval": 5}},
			"runBasedEscalations": []any{map[string]any{"__defaults": []any{}, "failedRunThreshold": 1}},
		},
	})
	news, err := plugin.MarshalProperties(storedInputs, plugin.MarshalOptions{KeepUnknowns: true, KeepSecrets: true})
	if err != nil {
		t.Fatal(err)
	}
	urn := resource.NewURN("test", "statecompat", "", tokens.Type(tc.resourceType), tc.name)
	_, err = srv.Diff(context.Background(), &pulumirpc.DiffRequest{
		Id:        "1234",
		Urn:       string(urn),
		Type:      tc.resourceType,
		Name:      tc.name,
		Olds:      marshal(t, tc.v2State()),
		News:      news,
		OldInputs: news,
	})
	if err == nil || !strings.Contains(err.Error(), `objectEncoder failed on property "alert_settings"`) {
		t.Fatalf("Diff against the stored v2.x inputs returned %v, want an alert_settings encoding error", err)
	}
}

// stateCompatCaseNamed returns the case with the given name.
func stateCompatCaseNamed(t *testing.T, name string) stateCompatCase {
	t.Helper()
	for _, c := range stateCompatCases(t) {
		if c.name == name {
			return c
		}
	}
	t.Fatalf("no case %s", name)
	return stateCompatCase{}
}

// deleteV2State deletes the v2.x state of tc. It fails the test if the provider sends anything
// but deletes to the API, or fails to send one when the state could be read.
func deleteV2State(t *testing.T, providerInfo tfbridge.ProviderInfo, tc stateCompatCase) error {
	t.Helper()
	deletes := 0
	srv := newTestProviderServerWithInfo(t, providerInfo, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected Checkly API request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		deletes++
		w.WriteHeader(http.StatusNoContent)
	})
	urn := resource.NewURN("test", "statecompat", "", tokens.Type(tc.resourceType), tc.name)
	_, err := srv.Delete(context.Background(), &pulumirpc.DeleteRequest{
		Id:         "1234",
		Urn:        string(urn),
		Type:       tc.resourceType,
		Name:       tc.name,
		Properties: marshal(t, tc.v2State()),
		OldInputs:  marshal(t, tc.v2Inputs),
	})
	// Upstream never deletes a code bundle: the API cleans it up once nothing uses it.
	if err == nil && deletes == 0 && tc.resourceType != "checkly:index/playwrightCodeBundle:PlaywrightCodeBundle" {
		t.Errorf("Delete did not call the API")
	}
	return err
}

// setTestVersion sets the provider version, which only the linker sets otherwise. Provider
// derives the Go SDK import path from it.
func setTestVersion() {
	if version.Version == "" {
		version.Version = "3.0.0-alpha.0+dev"
	}
}

// v2State returns the state that v2.x stores for the case.
func (tc stateCompatCase) v2State() map[string]any {
	state := map[string]any{"id": "1234"}
	maps.Copy(state, tc.v2Inputs)
	maps.Copy(state, tc.v2Outputs)
	if tc.v3ShapeFrom == "" {
		return state
	}
	upgraded := upgradeV2State(v2StateShapes[tc.v3ShapeFrom], resource.NewPropertyMapFromMap(state))
	upgraded["__meta"] = resource.NewStringProperty(`{"schema_version":"1"}`)
	return upgraded.Mappable()
}

// newTestProviderServer returns a configured provider server whose API URL points at a
// local server with the given handler. The provider gets dummy credentials.
func newTestProviderServer(t *testing.T, handler http.HandlerFunc) pulumirpc.ResourceProviderServer {
	t.Helper()
	return newTestProviderServerWithInfo(t, Provider(), handler)
}

// newTestProviderServerWithInfo is newTestProviderServer for the given provider mapping.
func newTestProviderServerWithInfo(
	t *testing.T, providerInfo tfbridge.ProviderInfo, handler http.HandlerFunc,
) pulumirpc.ResourceProviderServer {
	t.Helper()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)

	// The provider falls back to these variables for unset configuration, so they must
	// not point anywhere else either.
	t.Setenv("CHECKLY_API_URL", api.URL)
	t.Setenv("CHECKLY_API_KEY", "")
	t.Setenv("CHECKLY_ACCOUNT_ID", "")

	ctx := context.Background()
	srv, err := pfbridge.NewProviderServer(ctx, testLogSink{t}, providerInfo,
		pfbridge.ProviderMetadata{PackageSchema: testPackageSchema})
	if err != nil {
		t.Fatalf("creating provider server: %v", err)
	}

	config := marshal(t, map[string]any{ //nolint:gosec // apiKey holds a fake test value, not a credential.
		"apiKey":    "dummy-api-key",
		"accountId": "00000000-0000-4000-8000-000000000000",
		"apiUrl":    api.URL,
	})
	if _, err := srv.Configure(ctx, &pulumirpc.ConfigureRequest{
		Args:            config,
		AcceptSecrets:   true,
		AcceptResources: true,
	}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	return srv
}

func runStateCompatCase(t *testing.T, tc stateCompatCase) {
	ctx := context.Background()
	srv := newTestProviderServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Checkly API request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})

	urn := resource.NewURN("test", "statecompat", "", tokens.Type(tc.resourceType), tc.name)
	oldInputs := marshal(t, tc.v2Inputs)

	check, err := srv.Check(ctx, &pulumirpc.CheckRequest{
		Urn:        string(urn),
		Type:       tc.resourceType,
		Name:       tc.name,
		Olds:       oldInputs,
		News:       marshal(t, tc.v3Inputs),
		RandomSeed: []byte("statecompat"),
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	for _, f := range check.GetFailures() {
		t.Errorf("Check failure: %s: %s", f.GetProperty(), f.GetReason())
	}
	if t.Failed() {
		return
	}

	// Check fills defaults and computed properties, but must pass every property the program
	// sets through untouched, whatever shape the stored v2.x inputs had. Unmarshalling without
	// KeepSecrets replaces the properties v3 turned into secrets with their plain values.
	checked, err := plugin.UnmarshalProperties(check.GetInputs(),
		plugin.MarshalOptions{KeepUnknowns: true})
	if err != nil {
		t.Fatalf("unmarshalling the checked inputs: %v", err)
	}
	for k, want := range resource.NewPropertyMapFromMap(tc.v3Inputs) {
		if got := checked[k]; !got.DeepEquals(want) {
			t.Errorf("Check changed %s from %v to %v", k, want, got)
		}
	}

	resp, err := srv.Diff(ctx, &pulumirpc.DiffRequest{
		Id:        "1234",
		Urn:       string(urn),
		Type:      tc.resourceType,
		Name:      tc.name,
		Olds:      marshal(t, tc.v2State()),
		News:      check.GetInputs(),
		OldInputs: oldInputs,
	})
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	wantReplaces := []string{}
	if tc.wantReplacedProperty != "" {
		wantReplaces = []string{tc.wantReplacedProperty}
	}
	if !slices.Equal(resp.GetReplaces(), wantReplaces) {
		t.Errorf("the upgrade replaces the resource because of %v, want %v",
			resp.GetReplaces(), wantReplaces)
	}
	// A code bundle that is deleted before its replacement exists breaks every check suite
	// that still refers to it, so a replacement must always create the new resource first.
	if resp.GetDeleteBeforeReplace() {
		t.Error("the upgrade deletes the resource before replacing it")
	}
	t.Logf("changes: %v, diffs: %v", resp.GetChanges(), resp.GetDiffs())
	if tc.wantNoChanges && resp.GetChanges() != pulumirpc.DiffResponse_DIFF_NONE {
		t.Errorf("want no changes, got changes to %v", resp.GetDiffs())
	}
	state := tc.v2State()
	for _, p := range rewrittenProperties {
		if _, stored := state[p]; stored && slices.Contains(resp.GetDiffs(), p) {
			t.Errorf("the upgraded state changes %s", p)
		}
	}
}

func marshal(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := plugin.MarshalProperties(resource.NewPropertyMapFromMap(m), plugin.MarshalOptions{
		KeepUnknowns: true,
		KeepSecrets:  true,
	})
	if err != nil {
		t.Fatalf("marshalling properties: %v", err)
	}
	return s
}

// without returns a copy of m without the given keys.
func without(m map[string]any, keys ...string) map[string]any {
	out := maps.Clone(m)
	maps.DeleteFunc(out, func(k string, _ any) bool { return slices.Contains(keys, k) })
	return out
}

// testLogSink routes provider log messages to the test log.
type testLogSink struct{ t *testing.T }

func (s testLogSink) Log(_ context.Context, sev diag.Severity, urn resource.URN, msg string) error {
	s.t.Logf("[%s] %s: %s", sev, urn, msg)
	return nil
}

func (s testLogSink) LogStatus(_ context.Context, sev diag.Severity, urn resource.URN, msg string) error {
	s.t.Logf("[%s status] %s: %s", sev, urn, msg)
	return nil
}

// testCertificate returns a self-signed certificate and its private key, PEM encoded.
func testCertificate(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "statecompat.example.com"},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Unix(0, 0).AddDate(100, 0, 0),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

// codeBundleFile is one file of a code bundle archive.
type codeBundleFile struct{ name, content string }

// codeBundleFiles are the files that every code bundle archive in these tests holds.
// Upstream inspects the archive on every plan and rejects one without a lockfile at its
// root, or without @playwright/test in that lockfile. The Playwright configuration makes it
// a project upstream can derive a working directory from.
var codeBundleFiles = []codeBundleFile{
	{"package.json", `{
  "name": "statecompat",
  "private": true,
  "devDependencies": {
    "@playwright/test": "1.50.0"
  }
}
`},
	{"package-lock.json", `{
  "name": "statecompat",
  "lockfileVersion": 3,
  "requires": true,
  "packages": {
    "": {
      "name": "statecompat",
      "devDependencies": {
        "@playwright/test": "1.50.0"
      }
    },
    "node_modules/@playwright/test": {
      "version": "1.50.0",
      "dev": true
    }
  }
}
`},
	{"playwright.config.ts", "export default {};\n"},
}

// codeBundleNvmrc returns a .nvmrc holding the given Node.js version, one of the sources
// upstream reads the engine of a code bundle from.
func codeBundleNvmrc(version string) codeBundleFile {
	return codeBundleFile{".nvmrc", version + "\n"}
}

// codeBundleCacheHash is the dependency cache hash that upstream derives from the lockfile
// and the package.json files of codeBundleFiles. Upstream recomputes the whole metadata from
// the archive whenever the stored metadata carries another metadata version, so the hash has
// to match for the stored metadata to survive the plan. A Node.js version pin does not
// contribute to it. If a code bundle case starts reporting a replacement it does not want,
// recompute the hash by calling InspectLockfile on an archive writeCodeBundle wrote, from a
// checkout of the upstream provider: a changed hash means every existing code bundle is
// uploaded once more after the upgrade.
const codeBundleCacheHash = "b2e1f366f3c4208820bf08ffd0841daf4796e2c5807ff4b04623c9b0c6e401b5"

// writeCodeBundle writes a code bundle archive holding codeBundleFiles and extra, and
// returns its path together with the hex SHA-256 of its bytes.
func writeCodeBundle(t *testing.T, extra ...codeBundleFile) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range slices.Concat(codeBundleFiles, extra) {
		content := []byte(f.content)
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := os.WriteFile(file, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return file, hex.EncodeToString(sum[:])
}

// testCodeBundle returns a code bundle archive that names no Node.js version, together with
// the metadata that the provider stored for it at metadata version 7. Upstream raised the
// metadata version afterwards, so the provider recomputes the metadata from the archive and
// keeps the stored value, which holds the same values.
func testCodeBundle(t *testing.T) (string, string) {
	t.Helper()
	file, sum := writeCodeBundle(t)
	return file, base64.StdEncoding.EncodeToString([]byte(
		`{"v":7,"s256":"` + sum + `","pwv":"1.50.0","pm":"npm","ch":"` + codeBundleCacheHash + `","wd":"."}`))
}

// testCodeBundleWithNodePin returns a code bundle archive that pins Node.js 20, together with
// the metadata that the provider stored for it at metadata version 7. It stored the Node.js
// major that ran the pin; the provider now sends the pin as written, so the metadata it
// recomputes differs from the stored one and the plan replaces the code bundle.
func testCodeBundleWithNodePin(t *testing.T) (string, string) {
	t.Helper()
	file, sum := writeCodeBundle(t, codeBundleNvmrc("20"))
	return file, base64.StdEncoding.EncodeToString([]byte(
		`{"v":7,"s256":"` + sum + `","pwv":"1.50.0","pm":"npm","ch":"` + codeBundleCacheHash + `","wd":"."` +
			`,"en":"node","ev":"22","erv":"20","es":".nvmrc"}`))
}

// testCodeBundleWithUnchangedNodePin returns a code bundle archive that pins Node.js 22,
// together with the metadata that the provider stored for it at metadata version 7. It ran
// the pin on Node.js 22 and sends it as 22, so the metadata it recomputes holds the same
// values and the plan keeps the code bundle. Only a bundle whose Node.js version resolves to
// another value than the stored one is replaced.
func testCodeBundleWithUnchangedNodePin(t *testing.T) (string, string) {
	t.Helper()
	file, sum := writeCodeBundle(t, codeBundleNvmrc("22"))
	return file, base64.StdEncoding.EncodeToString([]byte(
		`{"v":7,"s256":"` + sum + `","pwv":"1.50.0","pm":"npm","ch":"` + codeBundleCacheHash + `","wd":"."` +
			`,"en":"node","ev":"22","erv":"22","es":".nvmrc"}`))
}

func stateCompatCases(t *testing.T) []stateCompatCase {
	certificate, privateKey := testCertificate(t)
	bundleFile, bundleMetadata := testCodeBundle(t)
	pinnedBundleFile, pinnedBundleMetadata := testCodeBundleWithNodePin(t)
	keptPinBundleFile, keptPinBundleMetadata := testCodeBundleWithUnchangedNodePin(t)
	locations := []any{"eu-west-1"}

	// v2.x stores alert settings with a list for each nested block; v3 uses objects.
	v2AlertSettings := map[string]any{
		"escalationType":               "RUN_BASED",
		"runBasedEscalations":          []any{map[string]any{"failedRunThreshold": 1}},
		"timeBasedEscalations":         []any{},
		"reminders":                    []any{map[string]any{"amount": 0, "interval": 5}},
		"parallelRunFailureThresholds": []any{map[string]any{"enabled": false, "percentage": 10}},
		"sslCertificates":              []any{},
	}
	v3AlertSettings := map[string]any{
		"escalationType":              "RUN_BASED",
		"runBasedEscalation":          map[string]any{"failedRunThreshold": 1},
		"reminders":                   map[string]any{"amount": 0, "interval": 5},
		"parallelRunFailureThreshold": map[string]any{"enabled": false, "percentage": 10},
	}
	retryStrategy := map[string]any{
		"type":               "FIXED",
		"baseBackoffSeconds": 60,
		"maxDurationSeconds": 600,
		"maxRetries":         2,
		"sameRegion":         true,
	}
	subscriptions := []any{map[string]any{"channelId": 42, "activated": true}}

	// v2.x refreshes alert settings from the API into the state of every check and
	// monitor, even when the program does not set them.
	v2MonitorOutputs := map[string]any{
		"alertSettings": map[string]any{
			"escalationType":               "RUN_BASED",
			"runBasedEscalations":          []any{map[string]any{"failedRunThreshold": 1}},
			"timeBasedEscalations":         []any{},
			"reminders":                    []any{map[string]any{"amount": 0, "interval": 5}},
			"parallelRunFailureThresholds": []any{map[string]any{"enabled": false, "percentage": 10}},
		},
		"useGlobalAlertSettings": true,
	}

	cases := []stateCompatCase{
		{
			name:         "AlertChannel",
			resourceType: "checkly:index/alertChannel:AlertChannel",
			v2Inputs: map[string]any{
				"email":              map[string]any{"address": "alerts@example.com"},
				"sendRecovery":       true,
				"sendFailure":        true,
				"sendDegraded":       false,
				"sslExpiry":          false,
				"sslExpiryThreshold": 30,
			},
			v3Inputs: map[string]any{
				"email":              map[string]any{"address": "alerts@example.com"},
				"sendRecovery":       true,
				"sendFailure":        true,
				"sendDegraded":       false,
				"sslExpiry":          false,
				"sslExpiryThreshold": 30,
			},
		},
		{
			name:         "AlertChannelWebhook",
			resourceType: "checkly:index/alertChannel:AlertChannel",
			v2Inputs: map[string]any{
				"webhook": map[string]any{
					"name":            "hook",
					"url":             "https://hooks.example.com/checkly",
					"method":          "POST",
					"headers":         map[string]any{"X-Source": "checkly"},
					"queryParameters": map[string]any{},
					"template":        "",
					"webhookSecret":   "",
					"webhookType":     "",
				},
				"sendRecovery":       true,
				"sendFailure":        true,
				"sendDegraded":       false,
				"sslExpiry":          false,
				"sslExpiryThreshold": 30,
			},
			v3Inputs: map[string]any{
				"webhook": map[string]any{
					"name":    "hook",
					"url":     "https://hooks.example.com/checkly",
					"method":  "POST",
					"headers": map[string]any{"X-Source": "checkly"},
				},
				"sendRecovery":       true,
				"sendFailure":        true,
				"sendDegraded":       false,
				"sslExpiry":          false,
				"sslExpiryThreshold": 30,
			},
		},
		{
			name:         "CheckAPI",
			resourceType: "checkly:index/check:Check",
			v2Inputs: map[string]any{
				"name":                 "api check",
				"type":                 "API",
				"activated":            true,
				"frequency":            10,
				"frequencyOffset":      0,
				"locations":            locations,
				"privateLocations":     []any{},
				"tags":                 []any{"pulumi"},
				"muted":                false,
				"shouldFail":           false,
				"runParallel":          false,
				"doubleCheck":          false,
				"degradedResponseTime": 10000,
				"maxResponseTime":      20000,
				"groupId":              0,
				"groupOrder":           0,
				"setupSnippetId":       0,
				"teardownSnippetId":    0,
				"localSetupScript":     "",
				"localTeardownScript":  "",
				"runtimeId":            "",
				"description":          "",
				"sslCheck":             false,
				"request": map[string]any{
					"method":          "GET",
					"url":             "https://api.example.com/health",
					"followRedirects": true,
					"skipSsl":         false,
					"headers":         map[string]any{"Accept": "application/json"},
					"queryParameters": map[string]any{},
					"body":            "",
					"bodyType":        "NONE",
					"ipFamily":        "IPv4",
					"assertions": []any{map[string]any{
						"source":     "STATUS_CODE",
						"comparison": "EQUALS",
						"target":     "200",
						"property":   "",
					}},
				},
				"alertSettings":             v2AlertSettings,
				"retryStrategy":             retryStrategy,
				"useGlobalAlertSettings":    false,
				"alertChannelSubscriptions": subscriptions,
				"environmentVariables":      map[string]any{},
				"environmentVariable":       []any{},
			},
			v2Outputs: map[string]any{
				"script": "",
			},
			v3Inputs: map[string]any{
				"name":                 "api check",
				"type":                 "API",
				"activated":            true,
				"frequency":            10,
				"locations":            locations,
				"tags":                 []any{"pulumi"},
				"degradedResponseTime": 10000,
				"maxResponseTime":      20000,
				"request": map[string]any{
					"method":          "GET",
					"url":             "https://api.example.com/health",
					"followRedirects": true,
					"headers":         map[string]any{"Accept": "application/json"},
					"bodyType":        "NONE",
					"ipFamily":        "IPv4",
					"assertions": []any{map[string]any{
						"source":     "STATUS_CODE",
						"comparison": "EQUALS",
						"target":     "200",
					}},
				},
				"alertSettings":             v3AlertSettings,
				"retryStrategy":             retryStrategy,
				"useGlobalAlertSettings":    false,
				"alertChannelSubscriptions": subscriptions,
			},
			wantNoChanges: true,
		},
		{
			name:         "CheckBrowser",
			resourceType: "checkly:index/check:Check",
			v2Inputs: map[string]any{
				"name":                   "browser check",
				"type":                   "BROWSER",
				"activated":              true,
				"frequency":              10,
				"locations":              locations,
				"privateLocations":       []any{},
				"tags":                   []any{},
				"muted":                  false,
				"shouldFail":             false,
				"runParallel":            false,
				"doubleCheck":            false,
				"script":                 "console.log('hello')",
				"runtimeId":              "",
				"sslCheckDomain":         "",
				"groupId":                0,
				"groupOrder":             0,
				"alertSettings":          v2AlertSettings,
				"useGlobalAlertSettings": true,
				"environmentVariables":   map[string]any{},
				"environmentVariable": []any{map[string]any{
					"key": "BASE_URL", "value": "https://example.com", "locked": false, "secret": false,
				}},
			},
			v2Outputs: map[string]any{
				"degradedResponseTime": 15000,
				"maxResponseTime":      30000,
				"description":          "",
				"localSetupScript":     "",
				"localTeardownScript":  "",
				"retryStrategy": map[string]any{
					"type": "NO_RETRIES", "baseBackoffSeconds": 0, "maxRetries": 0,
					"maxDurationSeconds": 0, "sameRegion": false,
				},
			},
			v3Inputs: map[string]any{
				"name":                   "browser check",
				"type":                   "BROWSER",
				"activated":              true,
				"frequency":              10,
				"locations":              locations,
				"script":                 "console.log('hello')",
				"alertSettings":          v3AlertSettings,
				"useGlobalAlertSettings": true,
				"environmentVariables": []any{map[string]any{
					"key": "BASE_URL", "value": "https://example.com", "locked": false, "secret": false,
				}},
			},
			wantNoChanges: true,
		},
		{
			name:         "CheckEnvironmentVariablesMap",
			resourceType: "checkly:index/check:Check",
			v2Inputs: map[string]any{
				"name":                 "env map check",
				"type":                 "BROWSER",
				"activated":            true,
				"frequency":            10,
				"locations":            locations,
				"script":               "console.log('hello')",
				"environmentVariables": map[string]any{"B_VAR": "2", "A_VAR": "1"},
				"environmentVariable":  []any{},
			},
			v2Outputs: map[string]any{
				"alertSettings":          v2MonitorOutputs["alertSettings"],
				"useGlobalAlertSettings": true,
				"degradedResponseTime":   15000,
				"maxResponseTime":        30000,
				"description":            "",
				"doubleCheck":            false,
				"localSetupScript":       "",
				"localTeardownScript":    "",
				"muted":                  false,
				"runParallel":            false,
				"shouldFail":             false,
				"retryStrategy": map[string]any{
					"type": "NO_RETRIES", "baseBackoffSeconds": 0, "maxRetries": 0,
					"maxDurationSeconds": 0, "sameRegion": false,
				},
			},
			v3Inputs: map[string]any{
				"name":      "env map check",
				"type":      "BROWSER",
				"activated": true,
				"frequency": 10,
				"locations": locations,
				"script":    "console.log('hello')",
				"environmentVariables": []any{
					map[string]any{"key": "A_VAR", "value": "1", "locked": false, "secret": false},
					map[string]any{"key": "B_VAR", "value": "2", "locked": false, "secret": false},
				},
			},
			wantNoChanges: true,
		},
		{
			name:         "CheckGroup",
			resourceType: "checkly:index/checkGroup:CheckGroup",
			v2Inputs: map[string]any{
				"name":             "group",
				"activated":        true,
				"muted":            false,
				"concurrency":      3,
				"locations":        locations,
				"privateLocations": []any{},
				"tags":             []any{"pulumi"},
				"runParallel":      false,
				"doubleCheck":      false,
				"runtimeId":        "",
				"setupSnippetId":   0,
				"apiCheckDefaults": map[string]any{
					"url":             "",
					"headers":         map[string]any{},
					"queryParameters": map[string]any{},
					"assertions":      []any{},
				},
				"alertSettings":             v2AlertSettings,
				"retryStrategy":             retryStrategy,
				"useGlobalAlertSettings":    false,
				"alertChannelSubscriptions": subscriptions,
				"environmentVariables":      map[string]any{},
				"environmentVariable": []any{map[string]any{
					"key": "TOKEN", "value": "secret", "locked": true, "secret": false,
				}},
			},
			v2Outputs: map[string]any{
				"localSetupScript":    "",
				"localTeardownScript": "",
			},
			v3Inputs: map[string]any{
				"name":                      "group",
				"activated":                 true,
				"concurrency":               3,
				"locations":                 locations,
				"tags":                      []any{"pulumi"},
				"alertSettings":             v3AlertSettings,
				"retryStrategy":             retryStrategy,
				"useGlobalAlertSettings":    false,
				"alertChannelSubscriptions": subscriptions,
				"environmentVariables": []any{map[string]any{
					"key": "TOKEN", "value": "secret", "locked": true, "secret": false,
				}},
			},
			wantNoChanges: true,
		},
		{
			name:         "CheckGroupV2",
			resourceType: "checkly:index/checkGroupV2:CheckGroupV2",
			v2Inputs: map[string]any{
				"name":        "group v2",
				"activated":   true,
				"muted":       false,
				"concurrency": 2,
				"tags":        []any{"pulumi"},
				"enforceLocations": map[string]any{
					"enabled":          true,
					"locations":        locations,
					"privateLocations": []any{},
				},
				"enforceAlertSettings": map[string]any{
					"enabled":                   true,
					"useGlobalAlertSettings":    true,
					"alertChannelSubscriptions": subscriptions,
				},
				"enforceSchedulingStrategy": map[string]any{
					"enabled":     true,
					"runParallel": true,
				},
				"apiCheckDefaults": map[string]any{
					"url":             "https://api.example.com",
					"headers":         map[string]any{"Accept": "application/json"},
					"queryParameters": map[string]any{},
					"assertions":      []any{},
				},
				"environmentVariables": []any{map[string]any{
					"key": "BASE_URL", "value": "https://example.com", "locked": false, "secret": false,
				}},
			},
			v2Outputs: map[string]any{
				"enforceRetryStrategy": map[string]any{"enabled": false},
			},
			v3Inputs: map[string]any{
				"name":        "group v2",
				"activated":   true,
				"concurrency": 2,
				"tags":        []any{"pulumi"},
				"enforceLocations": map[string]any{
					"enabled":   true,
					"locations": locations,
				},
				"enforceAlertSettings": map[string]any{
					"enabled":                   true,
					"useGlobalAlertSettings":    true,
					"alertChannelSubscriptions": subscriptions,
				},
				"enforceSchedulingStrategy": map[string]any{
					"enabled":     true,
					"runParallel": true,
				},
				"apiCheckDefaults": map[string]any{
					"url":     "https://api.example.com",
					"headers": map[string]any{"Accept": "application/json"},
				},
				"environmentVariables": []any{map[string]any{
					"key": "BASE_URL", "value": "https://example.com", "locked": false, "secret": false,
				}},
			},
			wantNoChanges: true,
		},
		{
			name:         "CheckGroupV2AlertSettings",
			resourceType: "checkly:index/checkGroupV2:CheckGroupV2",
			v2Inputs: map[string]any{
				"name": "group v2 alerts",
				"enforceAlertSettings": map[string]any{
					"enabled":                   true,
					"useGlobalAlertSettings":    false,
					"alertChannelSubscriptions": subscriptions,
					"alertSettings":             v2AlertSettings,
				},
			},
			v2Outputs: map[string]any{
				"activated":   true,
				"muted":       false,
				"concurrency": 1,
				"tags":        []any{},
				"apiCheckDefaults": map[string]any{
					"url": "", "headers": map[string]any{}, "queryParameters": map[string]any{},
					"assertions": []any{},
				},
				"enforceLocations":          map[string]any{"enabled": false},
				"enforceRetryStrategy":      map[string]any{"enabled": false},
				"enforceSchedulingStrategy": map[string]any{"enabled": false, "runParallel": false},
			},
			v3Inputs: map[string]any{
				"name": "group v2 alerts",
				"enforceAlertSettings": map[string]any{
					"enabled":                   true,
					"useGlobalAlertSettings":    false,
					"alertChannelSubscriptions": subscriptions,
					"alertSettings":             v3AlertSettings,
				},
			},
			wantNoChanges: true,
		},
		{
			name:         "ClientCertificate",
			resourceType: "checkly:index/clientCertificate:ClientCertificate",
			v2Inputs: map[string]any{
				"host":        "*.example.com",
				"certificate": certificate,
				"privateKey":  privateKey,
			},
			v3Inputs: map[string]any{
				"host":        "*.example.com",
				"certificate": certificate,
				"privateKey":  privateKey,
			},
			wantNoChanges: true,
		},
		{
			name:         "Dashboard",
			resourceType: "checkly:index/dashboard:Dashboard",
			v2Inputs:     map[string]any{"customUrl": "statecompat", "header": "Status"},
			v3Inputs:     map[string]any{"customUrl": "statecompat", "header": "Status"},
		},
		{
			name:         "DnsMonitor",
			resourceType: "checkly:index/dnsMonitor:DnsMonitor",
			v2Inputs: map[string]any{
				"name": "dns", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"query": "example.com", "recordType": "A"},
			},
			v2Outputs: v2MonitorOutputs,
			v3Inputs: map[string]any{
				"name": "dns", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"query": "example.com", "recordType": "A"},
			},
		},
		{
			name:         "EnvironmentVariable",
			resourceType: "checkly:index/environmentVariable:EnvironmentVariable",
			v2Inputs:     map[string]any{"key": "STATECOMPAT", "value": "value"},
			v3Inputs:     map[string]any{"key": "STATECOMPAT", "value": "value"},
		},
		{
			name:         "GrpcMonitor",
			resourceType: "checkly:index/grpcMonitor:GrpcMonitor",
			v2Inputs: map[string]any{
				"name": "grpc", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"host": "grpc.example.com", "port": 443, "grpcMode": "HEALTH"},
			},
			v2Outputs: map[string]any{
				"alertSettings":          v2MonitorOutputs["alertSettings"],
				"useGlobalAlertSettings": true,
				"shouldFail":             false,
				"retryStrategy": map[string]any{
					"type": "NO_RETRIES", "baseBackoffSeconds": 0, "maxDurationSeconds": 0,
					"maxRetries": 0, "sameRegion": false, "onlyOn": nil,
				},
			},
			v3Inputs: map[string]any{
				"name": "grpc", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"host": "grpc.example.com", "port": 443, "grpcMode": "HEALTH"},
			},
		},
		{
			name:         "HeartbeatCheck",
			resourceType: "checkly:index/heartbeatCheck:HeartbeatCheck",
			v2Inputs: map[string]any{
				"name": "heartbeat", "activated": true,
				"heartbeat": map[string]any{"period": 7, "periodUnit": "days", "grace": 1, "graceUnit": "days"},
			},
			v2Outputs: map[string]any{
				"description":            "",
				"muted":                  false,
				"alertSettings":          v2MonitorOutputs["alertSettings"],
				"useGlobalAlertSettings": true,
				"heartbeat": map[string]any{
					"period": 7, "periodUnit": "days", "grace": 1, "graceUnit": "days", "pingToken": "token",
				},
			},
			v3Inputs: map[string]any{
				"name": "heartbeat", "activated": true,
				"heartbeat": map[string]any{"period": 7, "periodUnit": "days", "grace": 1, "graceUnit": "days"},
			},
			wantNoChanges: true,
		},
		{
			name:         "HeartbeatMonitor",
			resourceType: "checkly:index/heartbeatMonitor:HeartbeatMonitor",
			v2Inputs: map[string]any{
				"name": "heartbeat monitor", "activated": true,
				"heartbeat": map[string]any{"period": 7, "periodUnit": "days", "grace": 1, "graceUnit": "days"},
			},
			v2Outputs: map[string]any{
				"description":            "",
				"muted":                  false,
				"alertSettings":          v2MonitorOutputs["alertSettings"],
				"useGlobalAlertSettings": true,
				"heartbeat": map[string]any{
					"period": 7, "periodUnit": "days", "grace": 1, "graceUnit": "days", "pingToken": "token",
				},
			},
			v3Inputs: map[string]any{
				"name": "heartbeat monitor", "activated": true,
				"heartbeat": map[string]any{"period": 7, "periodUnit": "days", "grace": 1, "graceUnit": "days"},
			},
			wantNoChanges: true,
		},
		{
			name:         "IcmpMonitor",
			resourceType: "checkly:index/icmpMonitor:IcmpMonitor",
			v2Inputs: map[string]any{
				"name": "icmp", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"hostname": "example.com"},
			},
			v2Outputs: v2MonitorOutputs,
			v3Inputs: map[string]any{
				"name": "icmp", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"hostname": "example.com"},
			},
		},
		{
			name:         "MaintenanceWindow",
			resourceType: "checkly:index/maintenanceWindow:MaintenanceWindow",
			v2Inputs: map[string]any{
				"name":              "maintenance",
				"startsAt":          "2030-01-01T00:00:00.000Z",
				"endsAt":            "2030-01-01T01:00:00.000Z",
				"repeatUnit":        "DAY",
				"repeatInterval":    1,
				"repeatEndsAt":      "2030-03-01T00:00:00.000Z",
				"tags":              []any{"pulumi"},
				"silenceAlertsTags": []any{},
				"pauseAllChecks":    false,
				"silenceAllAlerts":  false,
				"timezone":          "",
				"description":       "",
			},
			v3Inputs: map[string]any{
				"name":           "maintenance",
				"startsAt":       "2030-01-01T00:00:00.000Z",
				"endsAt":         "2030-01-01T01:00:00.000Z",
				"repeatUnit":     "DAY",
				"repeatInterval": 1,
				"repeatEndsAt":   "2030-03-01T00:00:00.000Z",
				"tags":           []any{"pulumi"},
			},
			wantNoChanges: true,
		},
		{
			name:         "PlaywrightCheckSuite",
			resourceType: "checkly:index/playwrightCheckSuite:PlaywrightCheckSuite",
			v2Inputs: map[string]any{
				"name": "suite", "activated": true, "frequency": 10, "locations": locations,
				"bundle": map[string]any{"id": "bundle-id", "metadata": bundleMetadata},
			},
			v2Outputs: v2MonitorOutputs,
			v3Inputs: map[string]any{
				"name": "suite", "activated": true, "frequency": 10, "locations": locations,
				"bundle": map[string]any{"id": "bundle-id", "metadata": bundleMetadata},
			},
		},
		// A check suite that sets an engine holds a runtime object that the stored state
		// filled before the runtime gained the computed resolvedEngine, which Checkly resolves
		// on the next create or update. Upgrading must leave the engine alone and must not
		// replace the check suite over the property the state does not hold yet.
		{
			name:         "PlaywrightCheckSuiteWithRuntime",
			resourceType: "checkly:index/playwrightCheckSuite:PlaywrightCheckSuite",
			v2Inputs: map[string]any{
				"name": "suite", "activated": true, "frequency": 10, "locations": locations,
				"bundle":  map[string]any{"id": "bundle-id", "metadata": bundleMetadata},
				"runtime": map[string]any{"engine": map[string]any{"name": "node", "version": "22"}},
			},
			v2Outputs: v2MonitorOutputs,
			v3Inputs: map[string]any{
				"name": "suite", "activated": true, "frequency": 10, "locations": locations,
				"bundle":  map[string]any{"id": "bundle-id", "metadata": bundleMetadata},
				"runtime": map[string]any{"engine": map[string]any{"name": "node", "version": "22"}},
			},
		},
		{
			name:          "PlaywrightCodeBundle",
			resourceType:  "checkly:index/playwrightCodeBundle:PlaywrightCodeBundle",
			v2Inputs:      map[string]any{"prebuiltArchive": map[string]any{"file": bundleFile}},
			v2Outputs:     map[string]any{"metadata": bundleMetadata},
			v3Inputs:      map[string]any{"prebuiltArchive": map[string]any{"file": bundleFile}},
			wantNoChanges: true,
		},
		// An archive that pins a Node.js version is the one code bundle the upgrade replaces:
		// the provider sends the pin as written where it used to reduce it to a Node.js major,
		// so the metadata it recomputes no longer matches the stored one. The replacement
		// uploads the archive once more and updates the check suites that use it.
		{
			name:                 "PlaywrightCodeBundleWithNodePin",
			resourceType:         "checkly:index/playwrightCodeBundle:PlaywrightCodeBundle",
			v2Inputs:             map[string]any{"prebuiltArchive": map[string]any{"file": pinnedBundleFile}},
			v2Outputs:            map[string]any{"metadata": pinnedBundleMetadata},
			v3Inputs:             map[string]any{"prebuiltArchive": map[string]any{"file": pinnedBundleFile}},
			wantReplacedProperty: "metadata",
		},
		// A pin that resolves to the same Node.js version as before is not enough to replace
		// the code bundle, which keeps the replacement above tied to the version that changed
		// rather than to the metadata version alone.
		{
			name:          "PlaywrightCodeBundleWithUnchangedNodePin",
			resourceType:  "checkly:index/playwrightCodeBundle:PlaywrightCodeBundle",
			v2Inputs:      map[string]any{"prebuiltArchive": map[string]any{"file": keptPinBundleFile}},
			v2Outputs:     map[string]any{"metadata": keptPinBundleMetadata},
			v3Inputs:      map[string]any{"prebuiltArchive": map[string]any{"file": keptPinBundleFile}},
			wantNoChanges: true,
		},
		{
			name:         "PrivateLocation",
			resourceType: "checkly:index/privateLocation:PrivateLocation",
			v2Inputs:     map[string]any{"name": "location", "slugName": "statecompat"},
			v3Inputs:     map[string]any{"name": "location", "slugName": "statecompat"},
		},
		{
			name:          "Snippet",
			resourceType:  "checkly:index/snippet:Snippet",
			v2Inputs:      map[string]any{"name": "snippet", "script": "console.log('hi')"},
			v3Inputs:      map[string]any{"name": "snippet", "script": "console.log('hi')"},
			wantNoChanges: true,
		},
		{
			name:         "SslMonitor",
			resourceType: "checkly:index/sslMonitor:SslMonitor",
			v2Inputs: map[string]any{
				"name": "ssl", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"hostname": "example.com"},
			},
			v2Outputs: v2MonitorOutputs,
			v3Inputs: map[string]any{
				"name": "ssl", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"hostname": "example.com"},
			},
		},
		{
			name:         "StatusPage",
			resourceType: "checkly:index/statusPage:StatusPage",
			v2Inputs: map[string]any{
				"name": "status", "url": "statecompat",
				"cards": []any{map[string]any{
					"name":               "card",
					"serviceAttachments": []any{map[string]any{"serviceId": "service-id"}},
				}},
			},
			v3Inputs: map[string]any{
				"name": "status", "url": "statecompat",
				"cards": []any{map[string]any{
					"name":               "card",
					"serviceAttachments": []any{map[string]any{"serviceId": "service-id"}},
				}},
			},
		},
		{
			name:          "StatusPageService",
			resourceType:  "checkly:index/statusPageService:StatusPageService",
			v2Inputs:      map[string]any{"name": "service"},
			v3Inputs:      map[string]any{"name": "service"},
			wantNoChanges: true,
		},
		{
			name:         "StatusPageV3",
			resourceType: "checkly:index/statusPageV3:StatusPageV3",
			v2Inputs:     map[string]any{"name": "status v3", "url": "statecompat-v3"},
			v3Inputs:     map[string]any{"name": "status v3", "url": "statecompat-v3"},
		},
		{
			name:         "StatusPageV3AutomationRule",
			resourceType: "checkly:index/statusPageV3AutomationRule:StatusPageV3AutomationRule",
			v2Inputs: map[string]any{
				"statusPageId": "page-id", "tags": []any{"pulumi"},
				"firstUpdate": "Investigating", "lastUpdate": "Resolved",
			},
			v3Inputs: map[string]any{
				"statusPageId": "page-id", "tags": []any{"pulumi"},
				"firstUpdate": "Investigating", "lastUpdate": "Resolved",
			},
		},
		{
			name:         "StatusPageV3Component",
			resourceType: "checkly:index/statusPageV3Component:StatusPageV3Component",
			v2Inputs:     map[string]any{"name": "component", "statusPageId": "page-id", "displayOrder": 1},
			v3Inputs:     map[string]any{"name": "component", "statusPageId": "page-id", "displayOrder": 1},
		},
		{
			name:         "TcpCheck",
			resourceType: "checkly:index/tcpCheck:TcpCheck",
			v2Inputs: map[string]any{
				"name": "tcp", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"hostname": "example.com", "port": 443},
			},
			v2Outputs: v2MonitorOutputs,
			v3Inputs: map[string]any{
				"name": "tcp", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"hostname": "example.com", "port": 443},
			},
		},
		{
			name:         "TcpMonitor",
			resourceType: "checkly:index/tcpMonitor:TcpMonitor",
			v2Inputs: map[string]any{
				"name": "tcp monitor", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"hostname": "example.com", "port": 443},
			},
			v2Outputs: map[string]any{
				"alertSettings":          v2MonitorOutputs["alertSettings"],
				"useGlobalAlertSettings": true,
				// v2.x had an onlyOn object without conditions, which the current schema dropped.
				"retryStrategy": map[string]any{
					"type": "FIXED", "baseBackoffSeconds": 60, "maxRetries": 2,
					"maxDurationSeconds": 600, "sameRegion": true, "onlyOn": map[string]any{},
				},
			},
			v3Inputs: map[string]any{
				"name": "tcp monitor", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"hostname": "example.com", "port": 443},
			},
		},
		{
			name:         "TracerouteMonitor",
			resourceType: "checkly:index/tracerouteMonitor:TracerouteMonitor",
			v2Inputs: map[string]any{
				"name": "traceroute", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"url": "example.com"},
			},
			v2Outputs: v2MonitorOutputs,
			v3Inputs: map[string]any{
				"name": "traceroute", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"url": "example.com"},
			},
		},
		{
			name:         "UrlMonitor",
			resourceType: "checkly:index/urlMonitor:UrlMonitor",
			v2Inputs: map[string]any{
				"name": "url", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"url": "https://example.com"},
			},
			v2Outputs: map[string]any{
				"alertSettings":          v2MonitorOutputs["alertSettings"],
				"useGlobalAlertSettings": true,
				"description":            "",
				"degradedResponseTime":   3000,
				"maxResponseTime":        5000,
				"muted":                  false,
				"runParallel":            false,
				"shouldFail":             false,
				"privateLocations":       []any{},
				"tags":                   []any{},
				"groupId":                0,
				"groupOrder":             0,
				"request": map[string]any{
					"url": "https://example.com", "followRedirects": true, "skipSsl": false,
					"ipFamily": "IPv4", "assertions": []any{},
				},
				"retryStrategy": map[string]any{
					"type": "NO_RETRIES", "baseBackoffSeconds": 0, "maxRetries": 0,
					"maxDurationSeconds": 0, "sameRegion": false,
				},
				"alertChannelSubscriptions": []any{},
			},
			v3Inputs: map[string]any{
				"name": "url", "activated": true, "frequency": 10, "locations": locations,
				"request": map[string]any{"url": "https://example.com"},
			},
			wantNoChanges: true,
		},
	}
	return append(cases, aliasCases(t, cases)...)
}

// aliasCases returns cases for moving a resource to its replacement with a Pulumi alias, such
// as `aliases: [{ type: "checkly:index/check:Check" }]` on an ApiCheck. The bridge does not
// call the upstream MoveResourceState, so the new type diffs the stored state of the old one.
// Each case reuses the v2.x state of an existing case under the new type.
func aliasCases(t *testing.T, cases []stateCompatCase) []stateCompatCase {
	t.Helper()
	byName := map[string]stateCompatCase{}
	for _, c := range cases {
		byName[c.name] = c
	}
	withName := func(m map[string]any, name string) map[string]any {
		m["name"] = name
		return m
	}
	alias := func(name, from, resourceType string, v3Inputs map[string]any) stateCompatCase {
		c, ok := byName[from]
		if !ok {
			t.Fatalf("no case %s", from)
		}
		return stateCompatCase{
			name:         name,
			resourceType: resourceType,
			v2Inputs:     c.v2Inputs,
			v2Outputs:    c.v2Outputs,
			v3Inputs:     v3Inputs,
		}
	}

	multistep := byName["CheckBrowser"]
	multistepInputs := maps.Clone(multistep.v2Inputs)
	multistepInputs["type"] = "MULTI_STEP"
	multistepInputs["name"] = "multistep check"
	byName["CheckMultistep"] = stateCompatCase{v2Inputs: multistepInputs, v2Outputs: multistep.v2Outputs}

	aliases := []stateCompatCase{
		alias("AliasCheckToApiCheck", "CheckAPI", "checkly:index/apiCheck:ApiCheck",
			without(byName["CheckAPI"].v3Inputs, "type")),
		alias("AliasCheckToBrowserCheck", "CheckBrowser", "checkly:index/browserCheck:BrowserCheck",
			without(byName["CheckBrowser"].v3Inputs, "type")),
		alias("AliasCheckToMultistepCheck", "CheckMultistep", "checkly:index/multistepCheck:MultistepCheck",
			withName(without(byName["CheckBrowser"].v3Inputs, "type"), "multistep check")),
		alias("AliasCheckGroupToCheckGroupV2", "CheckGroup", "checkly:index/checkGroupV2:CheckGroupV2",
			map[string]any{
				"name":        "group",
				"activated":   true,
				"concurrency": 3,
				"tags":        []any{"pulumi"},
				"environmentVariables": []any{map[string]any{
					"key": "TOKEN", "value": "secret", "locked": true, "secret": false,
				}},
			}),
		alias("AliasHeartbeatCheckToHeartbeatMonitor", "HeartbeatCheck",
			"checkly:index/heartbeatMonitor:HeartbeatMonitor", byName["HeartbeatCheck"].v3Inputs),
		alias("AliasTcpCheckToTcpMonitor", "TcpCheck", "checkly:index/tcpMonitor:TcpMonitor",
			byName["TcpCheck"].v3Inputs),
	}

	// The same moves for state that v3 has already rewritten, approximated by the output of the v2.x state rewrites
	// at schema version 1. TestRefreshRewritesV2State moves checks from state that a refresh
	// has actually rewritten.
	sources := map[string]string{
		"AliasCheckGroupToCheckGroupV2":         "checkly_check_group",
		"AliasHeartbeatCheckToHeartbeatMonitor": "checkly_heartbeat",
		"AliasTcpCheckToTcpMonitor":             "checkly_tcp_check",
	}
	for _, c := range slices.Clone(aliases) {
		if from, ok := sources[c.name]; ok {
			c.v3ShapeFrom = from
			c.name += "FromV3State"
			aliases = append(aliases, c)
		}
	}
	return aliases
}
