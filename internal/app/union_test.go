package app

import (
	"strings"
	"testing"

	"opencodebot/internal/docker"
	"opencodebot/internal/state"
)

func hasVolume(volumes []docker.Volume, source, target string) bool {
	for _, volume := range volumes {
		if volume.Source == source && volume.Target == target {
			return true
		}
	}
	return false
}

func hasOwnWorkspaceVolume(volumes []docker.Volume, name string) bool {
	return hasVolume(volumes, "/repos/"+name, "/workspace")
}

func TestUnionCreatesContextWithWorkspaceMounts(t *testing.T) {
	env := newTestEnv(t)
	env.addRepo("alpha")
	env.addRepo("beta")
	if err := env.app.CmdUnion(env.ctx, env.message("/union combo alpha beta:sub", 1),
		[]string{"combo", "alpha", "beta:sub"}); err != nil {
		t.Fatal(err)
	}
	repo, ok := env.app.Repo("combo")
	if !ok || repo.Kind != state.KindUnion {
		t.Fatalf("repo = %+v ok=%v", repo, ok)
	}
	if env.app.ActiveRepo(1) != "combo" {
		t.Fatalf("active = %q", env.app.ActiveRepo(1))
	}
	if len(repo.Children) != 2 || repo.Children[1].Dest != "sub" {
		t.Fatalf("children = %+v", repo.Children)
	}
	shell, err := env.app.GetShellContainer(env.ctx, "combo")
	if err != nil || shell == nil {
		t.Fatalf("shell = %v err=%v", shell, err)
	}
	volumes := env.docker.runCalls[len(env.docker.runCalls)-1].Volumes
	if hasOwnWorkspaceVolume(volumes, "combo") {
		t.Fatalf("union should not mount its own directory at /workspace: %+v", volumes)
	}
	if !hasVolume(volumes, "/repos/alpha", "/workspace/alpha") {
		t.Fatalf("missing alpha mount: %+v", volumes)
	}
	if !hasVolume(volumes, "/repos/beta", "/workspace/sub") {
		t.Fatalf("missing beta mount: %+v", volumes)
	}

	env.addRepo("gamma")
	if err := env.app.CmdMount(env.ctx, env.message("/mount gamma", 1), []string{"gamma"}); err != nil {
		t.Fatal(err)
	}
	repo, _ = env.app.Repo("combo")
	if len(repo.Mounts) != 1 || repo.Mounts[0] != "gamma" {
		t.Fatalf("mounts = %+v", repo.Mounts)
	}
	merged := env.docker.runCalls[len(env.docker.runCalls)-1].Volumes
	if hasOwnWorkspaceVolume(merged, "combo") {
		t.Fatalf("union should not mount its own directory at /workspace: %+v", merged)
	}
	if !hasVolume(merged, "/repos/gamma", "/opt/gamma") {
		t.Fatalf("missing /opt mount: %+v", merged)
	}
	if !hasVolume(merged, "/repos/alpha", "/workspace/alpha") {
		t.Fatalf("missing workspace mount after /mount: %+v", merged)
	}
}

func TestUnionNestedDestinations(t *testing.T) {
	env := newTestEnv(t)
	env.addRepo("alpha")
	env.addRepo("beta")
	env.addRepo("gamma")
	if err := env.app.CmdUnion(env.ctx, env.message("/union inner alpha:a beta:b", 1),
		[]string{"inner", "alpha:a", "beta:b"}); err != nil {
		t.Fatal(err)
	}
	if err := env.app.CmdUnion(env.ctx, env.message("/union outer inner:bee gamma", 1),
		[]string{"outer", "inner:bee", "gamma"}); err != nil {
		t.Fatal(err)
	}
	resolved, err := env.app.ResolveUnionChildren("outer")
	if err != nil {
		t.Fatal(err)
	}
	want := []resolvedChild{
		{Source: "alpha", Dest: "bee/a"},
		{Source: "beta", Dest: "bee/b"},
		{Source: "gamma", Dest: "gamma"},
	}
	if len(resolved) != len(want) {
		t.Fatalf("resolved = %+v", resolved)
	}
	for index := range want {
		if resolved[index] != want[index] {
			t.Fatalf("resolved[%d] = %+v want %+v", index, resolved[index], want[index])
		}
	}
	if _, err := env.app.GetShellContainer(env.ctx, "outer"); err != nil {
		t.Fatal(err)
	}
	volumes := env.docker.runCalls[len(env.docker.runCalls)-1].Volumes
	if hasOwnWorkspaceVolume(volumes, "outer") || hasOwnWorkspaceVolume(volumes, "inner") {
		t.Fatalf("union should not mount its own directory at /workspace: %+v", volumes)
	}
	if !hasVolume(volumes, "/repos/alpha", "/workspace/bee/a") || !hasVolume(volumes, "/repos/beta", "/workspace/bee/b") {
		t.Fatalf("nested mounts = %+v", volumes)
	}
}

func TestUnionValidation(t *testing.T) {
	env := newTestEnv(t)
	env.addRepo("alpha")
	cases := []struct {
		name string
		args []string
		text string
	}{
		{"missing", []string{"combo", "missing"}, "not found"},
		{"duplicate", []string{"combo", "alpha:same", "alpha:same"}, "used more than once"},
		{"self", []string{"combo", "combo"}, "cannot reference itself"},
		{"unsafe", []string{"combo", "alpha:../bad"}, "Invalid child"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := env.app.CmdUnion(env.ctx, env.message("/union "+strings.Join(tc.args, " "), 1), tc.args); err != nil {
				t.Fatal(err)
			}
			last := env.tg.messages[len(env.tg.messages)-1].Text
			if !strings.Contains(last, tc.text) {
				t.Fatalf("reply = %q", last)
			}
			if env.app.RepoExists("combo") {
				t.Fatal("invalid union should not be stored")
			}
		})
	}
	if err := env.app.CmdUnion(env.ctx, env.message("/union ../bad alpha", 1), []string{"../bad", "alpha"}); err != nil {
		t.Fatal(err)
	}
	if last := env.tg.messages[len(env.tg.messages)-1].Text; !strings.Contains(last, "Invalid union name") {
		t.Fatalf("reply = %q", last)
	}
}

func TestUnionPullAndPushAllChildren(t *testing.T) {
	env := newTestEnv(t)
	env.addRepo("alpha")
	env.addRepo("beta")
	if err := env.app.CmdUnion(env.ctx, env.message("/union combo alpha beta", 1),
		[]string{"combo", "alpha", "beta"}); err != nil {
		t.Fatal(err)
	}
	env.app.SetActiveContext(1, "combo")
	env.base.execFunc = func(options docker.ExecOptions) (docker.ExecResult, error) {
		return gitResultFor(options), nil
	}
	if err := env.app.CmdPull(env.ctx, env.message("/pull", 1), nil); err != nil {
		t.Fatal(err)
	}
	last := env.tg.edits[len(env.tg.edits)-1].Text
	if !strings.Contains(last, "Pulled all 2 repositories in union `combo`") ||
		!strings.Contains(last, "`alpha`") || !strings.Contains(last, "`beta`") {
		t.Fatalf("pull = %q", last)
	}
	if err := env.app.CmdPush(env.ctx, env.message("/push", 1), nil); err != nil {
		t.Fatal(err)
	}
	last = env.tg.edits[len(env.tg.edits)-1].Text
	if !strings.Contains(last, "Pushed all 2 repositories in union `combo`") {
		t.Fatalf("push = %q", last)
	}
}

func TestUnionPullAbortsOnFirstFailure(t *testing.T) {
	env := newTestEnv(t)
	env.addRepo("alpha")
	env.addRepo("beta")
	env.addRepo("gamma")
	if err := env.app.CmdUnion(env.ctx, env.message("/union combo alpha beta gamma", 1),
		[]string{"combo", "alpha", "beta", "gamma"}); err != nil {
		t.Fatal(err)
	}
	env.app.SetActiveContext(1, "combo")
	attempted := make(map[string]bool)
	env.base.execFunc = func(options docker.ExecOptions) (docker.ExecResult, error) {
		if len(options.Cmd) == 3 && strings.Contains(options.Cmd[2], "pull --rebase") {
			attempted[options.Workdir] = true
			if options.Workdir == "/repos/beta" {
				return docker.ExecResult{ExitCode: 1, Output: []byte("boom")}, nil
			}
		}
		return gitResultFor(options), nil
	}
	if err := env.app.CmdPull(env.ctx, env.message("/pull", 1), nil); err != nil {
		t.Fatal(err)
	}
	last := env.tg.edits[len(env.tg.edits)-1].Text
	if !strings.Contains(last, "stopped at `beta`") || !strings.Contains(last, "Pulled: `alpha`") {
		t.Fatalf("pull = %q", last)
	}
	if attempted["/repos/gamma"] {
		t.Fatalf("gamma should not be pulled after beta failed: %+v", attempted)
	}
}

func TestUnionPurgeKeepsChildren(t *testing.T) {
	env := newTestEnv(t)
	env.addRepo("alpha")
	if err := env.app.CmdUnion(env.ctx, env.message("/union combo alpha", 1), []string{"combo", "alpha"}); err != nil {
		t.Fatal(err)
	}
	env.base.execFunc = func(options docker.ExecOptions) (docker.ExecResult, error) {
		if len(options.Cmd) == 3 && strings.Contains(options.Cmd[2], "echo missing") {
			return docker.ExecResult{Output: []byte("empty\n")}, nil
		}
		return docker.ExecResult{}, nil
	}
	if err := env.app.CmdPurge(env.ctx, env.message("/purge combo", 1), []string{"combo"}); err != nil {
		t.Fatal(err)
	}
	if env.app.RepoExists("combo") {
		t.Fatal("union should be purged")
	}
	if !env.app.RepoExists("alpha") {
		t.Fatal("child repo must be kept")
	}
	if last := env.tg.edits[len(env.tg.edits)-1].Text; !strings.Contains(last, "child repositories were left untouched") {
		t.Fatalf("edits = %q", last)
	}
}
