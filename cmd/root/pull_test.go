package root

import (
	"bytes"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	testregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/protect"
)

// printAttestation reports the metadata a pull verified, and stays honest about
// a predicate it cannot read: the signature is valid either way.
func TestPrintAttestation(t *testing.T) {
	t.Parallel()

	data := []byte("version: \"2\"\n")
	stmt, err := protect.NewStatement("gtardif/myagent:v1", data, time.Date(2026, 9, 11, 8, 30, 0, 0, time.UTC))
	require.NoError(t, err)

	var buf bytes.Buffer
	printAttestation(cli.NewPrinter(&buf), stmt)
	out := buf.String()
	assert.Contains(t, out, "image:   index.docker.io/gtardif/myagent:v1")
	assert.Contains(t, out, "digest:  sha256:"+protect.SubjectDigest(data)["sha256"])
	assert.Contains(t, out, "created: 2026-09-11T08:30:00Z")

	// Nothing signed (symmetric encrypt-only artifact): nothing to print.
	buf.Reset()
	printAttestation(cli.NewPrinter(&buf), protect.Statement{})
	assert.Empty(t, buf.String())

	// An unknown predicate type is surfaced, not hidden behind blank metadata.
	unknown := stmt
	unknown.PredicateType = "https://docker.com/docker-agent/share/publication/v99"
	unknown.PredicateUnderstood = false
	buf.Reset()
	printAttestation(cli.NewPrinter(&buf), unknown)
	out = buf.String()
	assert.Contains(t, out, "image:   index.docker.io/gtardif/myagent:v1")
	assert.Contains(t, out, "not understood")
	assert.NotContains(t, out, "created:")

	// Unknown predicate fields of a known predicate type are shown, sorted, so
	// metadata added by a newer publisher is not silently swallowed.
	extended := stmt
	extended.Predicate.Unknown = map[string]string{"zeta": `"z"`, "builder": `"docker-agent/9.9.9"`}
	buf.Reset()
	printAttestation(cli.NewPrinter(&buf), extended)
	out = buf.String()
	assert.Less(t, strings.Index(out, "builder"), strings.Index(out, "zeta"))
	assert.Contains(t, out, `builder: "docker-agent/9.9.9"`)
}

// startPullTest isolates the content store and working directory, and returns
// the host of an empty local registry.
func startPullTest(t *testing.T) string {
	t.Helper()

	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })
	t.Setenv(envEncryptKey, "")
	t.Chdir(t.TempDir())

	server := httptest.NewServer(testregistry.New(testregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

// publishAgent bypasses `share push`, which would also fill the local store.
func publishAgent(t *testing.T, ref, yaml string) (digest string) {
	t.Helper()

	img, err := mutate.AppendLayers(empty.Image, static.NewLayer([]byte(yaml), types.OCIUncompressedLayer))
	require.NoError(t, err)
	img = mutate.Annotations(img, map[string]string{"io.docker.agent.version": "test"}).(v1.Image)
	require.NoError(t, crane.Push(img, ref, crane.Insecure))

	hash, err := img.Digest()
	require.NoError(t, err)
	return hash.String()
}

func runPull(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer
	cmd := newPullCmd()
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	err := cmd.ExecuteContext(t.Context())
	return out.String(), err
}

// On Windows, what follows a ":" in a file name is a hidden alternate stream.
func TestPull_FileNameIsPortable(t *testing.T) {
	registry := startPullTest(t)
	digest := publishAgent(t, registry+"/myorg/agent:v1", "version: \"2\"\n")
	host := strings.ReplaceAll(registry, ":", "_")

	tests := []struct {
		name, ref, want string
	}{
		{"no tag", "/myorg/agent", "_myorg_agent.yaml"},
		{"tag", "/myorg/agent:v1", "_myorg_agent_v1.yaml"},
		{"no tag, .yaml suffix", "/myorg/agent.yaml", "_myorg_agent.yaml.yaml"},
		{"tag with .yaml suffix", "/myorg/agent:v1.yaml", "_myorg_agent_v1.yaml.yaml"},
		{"digest", "/myorg/agent@" + digest, "_myorg_agent_" + strings.ReplaceAll(digest, ":", "_") + ".yaml"},
	}
	for _, ref := range []string{"/myorg/agent", "/myorg/agent.yaml", "/myorg/agent:v1.yaml"} {
		publishAgent(t, registry+ref, "version: \"2\"\n")
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())

			out, err := runPull(t, registry+tt.ref)
			require.NoError(t, err)
			assert.Contains(t, out, "Agent saved to "+host+tt.want)

			entries, err := os.ReadDir(".")
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, host+tt.want, entries[0].Name())
		})
	}
}

func TestPull_ExistingFile(t *testing.T) {
	const (
		older  = "version: \"2\" # older\n"
		newer  = "version: \"2\" # newer\n"
		edited = "version: \"2\" # edited\n"
	)

	tests := []struct {
		name       string
		lastPulled string // empty when the reference was never pulled
		local      string
		published  string
		args       []string
		wantKept   bool
	}{
		{name: "unedited", lastPulled: older, local: older, published: older},
		{name: "unedited, newer version published", lastPulled: older, local: older, published: newer},
		{name: "never pulled, same content", local: older, published: older},
		{name: "edited", lastPulled: older, local: edited, published: older, wantKept: true},
		{name: "edited, newer version published", lastPulled: older, local: edited, published: newer, wantKept: true},
		{name: "never pulled, other content", local: edited, published: older, wantKept: true},
		{name: "edited, forced", lastPulled: older, local: edited, published: older, args: []string{"--force"}},
		{name: "edited, newer version published, forced", lastPulled: older, local: edited, published: newer, args: []string{"--force"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := startPullTest(t)
			ref := registry + "/myorg/agent:v1"
			fileName := strings.ReplaceAll(registry, ":", "_") + "_myorg_agent_v1.yaml"

			if tt.lastPulled != "" {
				publishAgent(t, ref, tt.lastPulled)
				_, err := runPull(t, ref)
				require.NoError(t, err)
			}
			require.NoError(t, os.WriteFile(fileName, []byte(tt.local), 0o600))
			publishAgent(t, ref, tt.published)

			// A refused pull still updates the store: trying again must not go through.
			for range 2 {
				out, err := runPull(t, append([]string{ref}, tt.args...)...)
				got, readErr := os.ReadFile(fileName)
				require.NoError(t, readErr)

				if tt.wantKept {
					assert.Equal(t, tt.local, string(got))
					require.ErrorContains(t, err, fileName)
					require.ErrorContains(t, err, "--force")
					assert.NotContains(t, out, "Agent saved")
				} else {
					require.NoError(t, err)
					assert.Equal(t, tt.published, string(got))
				}
			}
		})
	}
}

func TestPull_FailedVerificationWritesNothing(t *testing.T) {
	registry := startPullTest(t)
	ref := registry + "/myorg/agent:v1"
	fileName := strings.ReplaceAll(registry, ":", "_") + "_myorg_agent_v1.yaml"
	publishAgent(t, ref, "version: \"2\"\n")

	args := []string{ref, "--force", "--key", "a symmetric secret long enough"}
	_, err := runPull(t, args...)
	require.ErrorContains(t, err, "verifying "+ref)
	assert.NoFileExists(t, fileName)

	require.NoError(t, os.WriteFile(fileName, []byte("edited"), 0o600))
	_, err = runPull(t, args...)
	require.ErrorContains(t, err, "verifying "+ref)
	got, err := os.ReadFile(fileName)
	require.NoError(t, err)
	assert.Equal(t, "edited", string(got))
}
