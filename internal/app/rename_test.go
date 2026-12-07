package app

import (
	"os"
	"strings"
	"testing"

	"opencodebot/internal/docker"
	"opencodebot/internal/state"
)

func TestRenameRepoMovesStorageAndRefreshesDependents(t *testing.T) {
	env := newTestEnv(t)
	oldWorker := env.addRepo("old")
	consumerWorker := env.addRepo("consumer")
	consumer, _ := env.app.Repo("consumer")
	consumer.Mounts = []string{"old"}
	if err := env.app.SetRepo("consumer", consumer); err != nil {
		t.Fatal(err)
	}
	env.addRepo("alpha")
	if err := env.app.CmdUnion(env.ctx, env.message("/union u old", 1), []string{"u", "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.app.GetShellContainer(env.ctx, "u"); err != nil {
		t.Fatal(err)
	}
	unionShell := env.repoShell("u")

	if err := env.app.SetSession(1, "old", "s1"); err != nil {
		t.Fatal(err)
	}
	env.app.SetActiveContext(1, "old")
	env.app.SetActiveContext(2, "old")
	oldData, err := env.app.prepareOpencodeData("old")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldData+"/opencode.db", []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}

	var moved bool
	env.base.execFunc = func(options docker.ExecOptions) (docker.ExecResult, error) {
		script := options.Cmd[len(options.Cmd)-1]
		if strings.Contains(script, "echo missing") {
			if strings.Contains(script, "/repos/old") {
				return docker.ExecResult{Output: []byte("empty\n")}, nil
			}
			return docker.ExecResult{Output: []byte("missing\n")}, nil
		}
		if strings.Contains(script, "mv --") {
			moved = true
			return docker.ExecResult{}, nil
		}
		return docker.ExecResult{}, nil
	}

	if err := env.app.CmdRename(env.ctx, env.message("/rename old new", 1), []string{"old", "new"}); err != nil {
		t.Fatal(err)
	}
	if !moved {
		t.Fatal("workspace directory was not moved")
	}
	if env.app.RepoExists("old") || !env.app.RepoExists("new") {
		t.Fatalf("old=%v new=%v", env.app.RepoExists("old"), env.app.RepoExists("new"))
	}
	renamed, _ := env.app.Repo("new")
	if renamed.URL != "https://example.com/old" || renamed.Kind != state.KindRepo {
		t.Fatalf("renamed = %+v", renamed)
	}
	if renamed.ContainerID != "" || renamed.ShellContainerID != "" {
		t.Fatalf("container ids = %q/%q", renamed.ContainerID, renamed.ShellContainerID)
	}
	if oldWorker.removed == 0 {
		t.Fatal("old worker was not removed")
	}
	if env.app.ActiveRepo(1) != "new" || env.app.ActiveRepo(2) != "new" {
		t.Fatalf("active = %q/%q", env.app.ActiveRepo(1), env.app.ActiveRepo(2))
	}
	if env.app.Session(1, "new") != "s1" || env.app.Session(1, "old") != "" {
		t.Fatalf("sessions = %q/%q", env.app.Session(1, "new"), env.app.Session(1, "old"))
	}
	if _, err := os.Stat(env.app.opencodeDataPath("new") + "/opencode.db"); err != nil {
		t.Fatalf("opencode data not moved: %v", err)
	}
	if _, err := os.Stat(oldData); !os.IsNotExist(err) {
		t.Fatalf("old opencode data still exists: %v", err)
	}

	consumer, _ = env.app.Repo("consumer")
	if len(consumer.Mounts) != 1 || consumer.Mounts[0] != "new" {
		t.Fatalf("consumer mounts = %+v", consumer.Mounts)
	}
	if consumerWorker.removed == 0 || consumer.ContainerID != "" || consumer.ShellContainerID != "" {
		t.Fatalf("consumer not refreshed: removed=%d ids=%q/%q", consumerWorker.removed, consumer.ContainerID, consumer.ShellContainerID)
	}
	union, _ := env.app.Repo("u")
	if len(union.Children) != 1 || union.Children[0].Source != "new" || union.Children[0].Dest != "old" {
		t.Fatalf("union children = %+v", union.Children)
	}
	if unionShell.removed == 0 || union.ContainerID != "" || union.ShellContainerID != "" {
		t.Fatalf("union not refreshed: removed=%d ids=%q/%q", unionShell.removed, union.ContainerID, union.ShellContainerID)
	}
	if last := env.tg.edits[len(env.tg.edits)-1].Text; !strings.Contains(last, "Renamed `old` to `new`") ||
		!strings.Contains(last, "dependent context") {
		t.Fatalf("edits = %q", last)
	}
}

func TestRenameUnion(t *testing.T) {
	env := newTestEnv(t)
	env.addRepo("alpha")
	if err := env.app.CmdUnion(env.ctx, env.message("/union u alpha", 1), []string{"u", "alpha"}); err != nil {
		t.Fatal(err)
	}
	if err := env.app.CmdRename(env.ctx, env.message("/rename u u2", 1), []string{"u", "u2"}); err != nil {
		t.Fatal(err)
	}
	repo, ok := env.app.Repo("u2")
	if !ok || repo.Kind != state.KindUnion {
		t.Fatalf("renamed union = %+v ok=%v", repo, ok)
	}
	if len(repo.Children) != 1 || repo.Children[0].Source != "alpha" {
		t.Fatalf("children = %+v", repo.Children)
	}
	if env.app.ActiveRepo(1) != "u2" {
		t.Fatalf("active = %q", env.app.ActiveRepo(1))
	}
}

func TestRenameValidation(t *testing.T) {
	env := newTestEnv(t)
	env.addRepo("alpha")
	env.addRepo("beta")
	cases := []struct {
		name string
		args []string
		text string
	}{
		{"missing", []string{"missing", "other"}, "not found"},
		{"existing", []string{"alpha", "beta"}, "already exists"},
		{"unsafe-new", []string{"alpha", "../bad"}, "Invalid context name"},
		{"unsafe-old", []string{"../bad", "other"}, "Invalid context name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := env.app.CmdRename(env.ctx, env.message("/rename "+strings.Join(tc.args, " "), 1), tc.args); err != nil {
				t.Fatal(err)
			}
			last := env.tg.messages[len(env.tg.messages)-1].Text
			if !strings.Contains(last, tc.text) {
				t.Fatalf("reply = %q", last)
			}
		})
	}
	if err := env.app.CmdRename(env.ctx, env.message("/rename alpha alpha", 1), []string{"alpha", "alpha"}); err != nil {
		t.Fatal(err)
	}
	if env.app.ActiveRepo(1) != "alpha" {
		t.Fatalf("active = %q", env.app.ActiveRepo(1))
	}
}
