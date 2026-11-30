package sandbox

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/skills"
)

// e2eSkillWriter adapts the real gVisor provider to skills.WorkspaceWriter, the
// same way domain/agents does in production.
type e2eSkillWriter struct {
	p  *GVisorProvider
	id string
}

func (w e2eSkillWriter) Exec(ctx context.Context, command string) (string, int, error) {
	res, err := w.p.Exec(ctx, w.id, &ExecRequest{Command: command, TimeoutMs: 60000})
	if err != nil {
		return "", 0, err
	}
	return res.Stdout, res.ExitCode, nil
}

func (w e2eSkillWriter) WriteFile(ctx context.Context, path string, content []byte) error {
	return w.p.WriteFile(ctx, w.id, &FileWriteRequest{FilePath: path, Content: string(content)})
}

// e2eBundleReader serves a fixed file set per skill.
type e2eBundleReader struct {
	files map[uuid.UUID][]skills.SkillFile
}

func (r *e2eBundleReader) ListFilesWithContent(_ context.Context, id uuid.UUID) ([]skills.SkillFile, error) {
	return r.files[id], nil
}

// TestSkillMaterializationE2E is task 5.4: a skill's files are materialised into
// a real workspace, the executable script runs there, and the reference file
// reads back. It also covers the "an updated skill replaces its files" scenario
// against a real filesystem.
//
// The standard-runtime pass always runs. The gVisor pass runs the same
// materialisation under runsc — what production runs — but only when
// MEMORY_SANDBOX_RUNTIME explicitly asks for it, because whether a host
// advertises runsc is an infra decision and a generic unit job must not depend
// on it (#1631, #1634). A runsc-only failure (a write path it refuses, a mode it
// cannot apply, an exec of a script from a mount) must not reach production
// unobserved, so a job that does ask for runsc and does not get it is red.
//
// It is deliberately NOT short-gated: server.yml's unit job is the only server
// job on the Docker-capable memory runners that executes this package, and
// skipping the standard pass there is how runc coverage would disappear. Docker
// itself is still a skip (skipWithoutDocker): a host without a daemon cannot run
// either pass.
func TestSkillMaterializationE2E(t *testing.T) {
	skipWithoutDocker(t)

	requested, err := gVisorRuntimeRequested()
	require.NoError(t, err)

	for _, mode := range []string{"standard", "gvisor"} {
		t.Run(mode, func(t *testing.T) {
			forceStandard := mode == "standard"
			if !forceStandard && !requested {
				t.Skipf("%s does not request gvisor; the gVisor pass runs only on a host that advertises runsc, and host runtime availability is an infra decision (see #1631)", sandboxRuntimeEnv)
			}
			p, err := NewGVisorProvider(testLogger(), &GVisorProviderConfig{
				ForceStandardRuntime: forceStandard,
			})
			require.NoError(t, err, "failed to create GVisorProvider")
			if !forceStandard {
				// The request was explicit: a daemon without runsc fails here
				// instead of letting the test quietly fall back to runc.
				requireGVisorRuntime(t, p)
			}
			runSkillMaterialization(t, p)
		})
	}
}

// runSkillMaterialization exercises the stored bundle against a real workspace
// created by p. The caller decides which runtime p is pinned to.
func runSkillMaterialization(t *testing.T, p *GVisorProvider) {
	t.Helper()

	created, err := p.Create(t.Context(), &CreateContainerRequest{
		ContainerType: ContainerTypeAgentSandbox,
	})
	require.NoError(t, err, "failed to create workspace")
	require.NotEmpty(t, created.ProviderID)
	destroyOnCleanup(t, p, created.ProviderID)

	sk := &skills.Skill{ID: uuid.New(), Name: "greeter", Description: "Greets.", Content: "body"}
	reader := &e2eBundleReader{files: map[uuid.UUID][]skills.SkillFile{
		sk.ID: {
			{SkillID: sk.ID, Path: "scripts/greet.sh", Content: []byte("#!/bin/sh\necho hello-from-skill\n"), Mode: skills.FileModeExec},
			{SkillID: sk.ID, Path: "references/note.md", Content: []byte("# Reference note\n"), Mode: skills.FileModeData},
			// A path with shell metacharacters must be written literally, not
			// expanded by the provider's file command.
			{SkillID: sk.ID, Path: "references/$(id).md", Content: []byte("literal\n"), Mode: skills.FileModeData},
		},
	}}
	writer := e2eSkillWriter{p: p, id: created.ProviderID}

	layout, err := skills.Materialize(t.Context(), writer, reader, []*skills.Skill{sk})
	require.NoError(t, err)
	require.NotNil(t, layout, "materialisation must report where it wrote")
	dir := layout.PathFor("greeter")
	require.NotEmpty(t, dir)
	t.Logf("materialised greeter at %s (runtime %q)", dir, p.runtimeName)

	// The script was stored executable and is executable on disk.
	run, err := p.Exec(t.Context(), created.ProviderID, &ExecRequest{
		Command:   "./scripts/greet.sh",
		Workdir:   dir,
		TimeoutMs: 30000,
	})
	require.NoError(t, err, "failed to run the materialised script")
	require.Equal(t, 0, run.ExitCode, "stdout=%q stderr=%q", run.Stdout, run.Stderr)
	assert.Contains(t, run.Stdout, "hello-from-skill")

	// The reference reads back through the workspace file API.
	read, err := p.ReadFile(t.Context(), created.ProviderID, &FileReadRequest{FilePath: dir + "/references/note.md"})
	require.NoError(t, err)
	assert.Contains(t, read.Content, "Reference note")

	// A metacharacter path is a literal filename on disk, not an expansion.
	literal, err := p.Exec(t.Context(), created.ProviderID, &ExecRequest{
		Command:   `test -f 'references/$(id).md' && cat 'references/$(id).md'`,
		Workdir:   dir,
		TimeoutMs: 30000,
	})
	require.NoError(t, err)
	require.Equal(t, 0, literal.ExitCode, "the metacharacter path must exist literally")
	assert.Equal(t, "literal\n", literal.Stdout)

	// Replacing the bundle removes a file the new version no longer has, and
	// keeps the new one executable.
	reader.files[sk.ID] = []skills.SkillFile{
		{SkillID: sk.ID, Path: "scripts/new.sh", Content: []byte("#!/bin/sh\necho new\n"), Mode: skills.FileModeExec},
	}
	_, err = skills.Materialize(t.Context(), writer, reader, []*skills.Skill{sk})
	require.NoError(t, err)

	gone, err := p.Exec(t.Context(), created.ProviderID, &ExecRequest{
		Command:   "test -e scripts/greet.sh",
		Workdir:   dir,
		TimeoutMs: 30000,
	})
	require.NoError(t, err)
	assert.NotEqual(t, 0, gone.ExitCode, "the replaced script must be gone, not merged")

	fresh, err := p.Exec(t.Context(), created.ProviderID, &ExecRequest{
		Command:   "test -x scripts/new.sh",
		Workdir:   dir,
		TimeoutMs: 30000,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, fresh.ExitCode, "the replacement script must be executable")
}
