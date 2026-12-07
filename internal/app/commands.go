package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"os"
	"path"
	"regexp"
	"strings"

	"opencodebot/internal/config"
	"opencodebot/internal/docker"
	"opencodebot/internal/opencode"
	"opencodebot/internal/state"
	"opencodebot/internal/telegram"
)

func messageTarget(update *telegram.Update) (int64, int) {
	if update == nil {
		return 0, 0
	}
	if update.Message != nil {
		return update.ChatID, update.Message.ID
	}
	if update.Callback != nil && update.Callback.Message != nil {
		return update.ChatID, update.Callback.Message.ID
	}
	return update.ChatID, 0
}

func (a *App) replyMarkdown(ctx context.Context, update *telegram.Update, text string) (*telegram.Message, error) {
	chatID, replyTo := messageTarget(update)
	return a.Telegram.SendMessage(ctx, chatID, text, telegram.SendOptions{Markdown: true, ReplyTo: replyTo})
}

func (a *App) editStatus(ctx context.Context, status *telegram.Message, text string) {
	if status == nil {
		return
	}
	if err := a.Telegram.EditMessageText(ctx, status.ChatID, status.ID, text, telegram.SendOptions{Markdown: true}); err != nil {
		a.Logger.Printf("Could not edit status message: %v", err)
	}
}

// RemovePendingPlanButton removes the chat's pending plan keyboard, if any.
func (a *App) RemovePendingPlanButton(ctx context.Context, chatID int64) {
	if messageID, ok := a.TakePendingPlanMessage(chatID); ok {
		if err := a.Telegram.EditReplyMarkup(ctx, chatID, messageID, nil); err != nil {
			a.Logger.Printf("Could not remove the plan button from %d: %v", messageID, err)
		}
	}
}

func (a *App) removeRepoContainers(ctx context.Context, name string, repo *state.Repo) {
	references := []string{workerContainerName(name), shellContainerName(name)}
	if repo != nil {
		references = append(references, repo.ContainerID, repo.ShellContainerID)
	}
	seenReferences := make(map[string]bool)
	seenIDs := make(map[string]bool)
	for _, reference := range references {
		if reference == "" || seenReferences[reference] {
			continue
		}
		seenReferences[reference] = true
		container, err := a.Docker.GetContainer(ctx, reference)
		if err != nil {
			continue
		}
		if seenIDs[container.ID()] {
			continue
		}
		seenIDs[container.ID()] = true
		a.RemoveContainer(ctx, container)
	}
}

func (a *App) clearRepoPendingPlans(ctx context.Context, name string) {
	for chatID, activeName := range a.ActiveContextCopy() {
		if activeName == name {
			a.RemovePendingPlanButton(ctx, chatID)
		}
	}
}

func (a *App) resetRepoSessions(ctx context.Context, name string) error {
	if err := a.ForgetSessionsForRepo(name); err != nil {
		return err
	}
	a.clearRepoPendingPlans(ctx, name)
	return nil
}

func (a *App) removeRepoFromMounts(name string) error {
	for _, repoName := range a.RepoKeys() {
		repo, ok := a.Repo(repoName)
		if !ok || len(repo.Mounts) == 0 {
			continue
		}
		changed := false
		var mounts []string
		for _, mount := range repo.Mounts {
			if mount == name {
				changed = true
				continue
			}
			mounts = append(mounts, mount)
		}
		if changed {
			repo.Mounts = mounts
			if err := a.SetRepo(repoName, repo); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) removeRepoFromChildren(name string) error {
	for _, repoName := range a.RepoKeys() {
		repo, ok := a.Repo(repoName)
		if !ok || len(repo.Children) == 0 {
			continue
		}
		changed := false
		var children []state.Child
		for _, child := range repo.Children {
			if child.Source == name {
				changed = true
				continue
			}
			children = append(children, child)
		}
		if changed {
			repo.Children = children
			if err := a.SetRepo(repoName, repo); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) forgetRepo(ctx context.Context, name string) error {
	if err := a.resetRepoSessions(ctx, name); err != nil {
		return err
	}
	if err := a.removeRepoFromMounts(name); err != nil {
		return err
	}
	if err := a.removeRepoFromChildren(name); err != nil {
		return err
	}
	if err := a.DeleteRepo(name); err != nil {
		return err
	}
	return a.removeOpencodeData(name)
}

func (a *App) repoVolumes(name string) ([]docker.Volume, error) {
	volumes := []docker.Volume{
		{
			Source: a.repoBasePath(name),
			Target: config.WorkspaceDir,
			Mode:   "rw",
		},
		{
			Source: a.Cfg.UploadsDir,
			Target: a.Cfg.UploadsDir,
			Mode:   "ro",
		},
	}
	repo, hasRepo := a.Repo(name)
	if !hasRepo {
		return volumes, nil
	}
	if repo.Kind == state.KindUnion {
		children, err := a.ResolveUnionChildren(name)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			volumes = append(volumes, docker.Volume{
				Source: a.repoBasePath(child.Source),
				Target: path.Join(config.WorkspaceDir, child.Dest),
				Mode:   "rw",
			})
		}
	}
	for _, mount := range repo.Mounts {
		volumes = append(volumes, docker.Volume{
			Source: path.Join(a.Cfg.ReposDir, mount),
			Target: config.MountDir + "/" + mount,
			Mode:   "rw",
		})
	}
	return volumes, nil
}

func (a *App) createWorkerContainer(ctx context.Context, name string) (docker.Container, error) {
	volumes, err := a.workerVolumes(name)
	if err != nil {
		return nil, err
	}
	environment := a.WorkerEnvironment()
	environment["OPENCODE_DB"] = config.OpenCodeDBPath
	return a.Docker.RunContainer(ctx, docker.RunOptions{
		Image:         config.WorkerImage,
		Name:          workerContainerName(name),
		Environment:   environment,
		Volumes:       volumes,
		WorkingDir:    config.WorkspaceDir,
		RestartPolicy: "unless-stopped",
	})
}

func (a *App) createShellContainer(ctx context.Context, name string) (docker.Container, error) {
	volumes, err := a.repoVolumes(name)
	if err != nil {
		return nil, err
	}
	return a.Docker.RunContainer(ctx, docker.RunOptions{
		Image:         config.ShellImage,
		Name:          shellContainerName(name),
		Environment:   a.ShellEnvironment(),
		Volumes:       volumes,
		WorkingDir:    config.WorkspaceDir,
		RestartPolicy: "unless-stopped",
	})
}

func (a *App) ensureRepoContainers(ctx context.Context, name string) (docker.Container, docker.Container, error) {
	repo, _ := a.Repo(name)
	workerID, shellID := "", ""
	if repo != nil {
		workerID = repo.ContainerID
		shellID = repo.ShellContainerID
	}
	worker, err := a.getRunningContainer(ctx, workerID, workerContainerName(name))
	if err != nil {
		return nil, nil, err
	}
	if worker == nil {
		worker, err = a.createWorkerContainer(ctx, name)
		if err != nil {
			return nil, nil, err
		}
	}
	shell, err := a.getRunningContainer(ctx, shellID, shellContainerName(name))
	if err != nil {
		return worker, nil, err
	}
	if shell == nil {
		shell, err = a.createShellContainer(ctx, name)
		if err != nil {
			return worker, nil, err
		}
	}
	return worker, shell, nil
}

func (a *App) recreateRepoContainers(ctx context.Context, name string) (docker.Container, error) {
	repo, _ := a.Repo(name)
	a.removeRepoContainers(ctx, name, repo)
	worker, shell, err := a.ensureRepoContainers(ctx, name)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		repo = &state.Repo{}
	}
	repo.ContainerID = worker.ID()
	repo.ShellContainerID = shell.ID()
	if err := a.SetRepo(name, repo); err != nil {
		return nil, err
	}
	return worker, nil
}

func (a *App) applyDefaultModelSelection(repo *state.Repo) {
	if a.Cfg.Catalog.Entry(repo.Model) == nil {
		repo.Model = a.Cfg.Catalog.DefaultID
		repo.Variant = a.Cfg.Catalog.DefaultVariant
		repo.VariantSet = true
	} else if !repo.VariantSet {
		repo.VariantSet = true
		if repo.Model == a.Cfg.Catalog.DefaultID {
			repo.Variant = a.Cfg.Catalog.DefaultVariant
		} else {
			repo.Variant = nil
		}
	}
}

type setupFailure struct {
	message string
}

func (a *App) setupRepo(ctx context.Context, status *telegram.Message, name, remoteURL string) (bool, bool) {
	baseContainer := a.BaseContainer()
	repoDir := a.repoBasePath(name)

	fail := func(failure setupFailure) (bool, bool) {
		a.editStatus(ctx, status, failure.message)
		return false, false
	}

	workspace, err := InspectWorkspace(ctx, baseContainer, repoDir)
	if err != nil {
		a.Logger.Printf("Error inspecting workspace: %v", err)
	}
	switch workspace {
	case "not-dir":
		return fail(setupFailure{
			message: fmt.Sprintf("`%s` already exists and is not a directory. Refusing to set up `%s`.", repoDir, name),
		})
	case "non-git":
		return fail(setupFailure{
			message: fmt.Sprintf("Directory `%s` is not empty and is not a git repository. Refusing to set up `%s`.", repoDir, name),
		})
	case "git-locked":
		return fail(setupFailure{
			message: fmt.Sprintf("`%s` has a stale `index.lock` (another git process may be running). "+
				"Refusing to set up `%s`.", repoDir, name),
		})
	}

	if workspace == "missing" {
		if err := EnsureContainerDirectory(ctx, baseContainer, repoDir); err != nil {
			return fail(setupFailure{
				message: fmt.Sprintf("Could not prepare `%s`: `%v`", repoDir, err),
			})
		}
		workspace = "empty"
	}

	workspacePath := repoDir
	if workspace == "git" {
		a.editStatus(ctx, status, fmt.Sprintf("Verifying remote of existing clone for `%s`...", name))
		remoteResult, _ := RunGit(ctx, baseContainer, workspacePath, []string{"config", "--get", "remote.origin.url"}, nil)
		existingURL := strings.TrimSpace(string(remoteResult.Output))
		if remoteResult.ExitCode != 0 || existingURL == "" {
			return fail(setupFailure{message: fmt.Sprintf("Existing directory `%s` is a git repository without an `origin` remote. "+
				"Refusing to set up `%s`.", name, name)})
		}
		if NormalizeRepoURL(existingURL) != NormalizeRepoURL(remoteURL) {
			return fail(setupFailure{message: fmt.Sprintf("Remote URL mismatch for `%s`:\n"+
				"*existing:* `%s`\n*requested:* `%s`\nRefusing to set up `%s`.", name, existingURL, remoteURL, name)})
		}
		a.editStatus(ctx, status, fmt.Sprintf("Existing clone found for `%s` with matching remote. Pulling latest changes...", name))
		updateResult, _ := RunGit(ctx, baseContainer, workspacePath, []string{"pull", "--ff-only"}, []string{"rebase.autoStash=true"})
		if updateResult.ExitCode != 0 {
			details := string(updateResult.Output)
			return fail(setupFailure{message: fmt.Sprintf("Could not update existing repository `%s`:\n%s\n"+
				"Resolve the conflict (or remove the directory) and try again.", name, opencode.FormatUntrustedOutput(details, 2000))})
		}
	} else {
		a.editStatus(ctx, status, fmt.Sprintf("Cloning `%s` into %s...", remoteURL, repoDir))
		cloneResult, _ := RunGit(ctx, baseContainer, workspacePath, []string{"clone", remoteURL, "."}, nil)
		if cloneResult.ExitCode != 0 {
			details := string(cloneResult.Output)
			return fail(setupFailure{message: "Failed to clone repository:\n" + opencode.FormatUntrustedOutput(details, 2000)})
		}
	}

	existing := &state.Repo{}
	if current, ok := a.Repo(name); ok {
		copy := *current
		copy.Mounts = append([]string(nil), current.Mounts...)
		copy.Extra = make(map[string]json.RawMessage, len(current.Extra))
		for key, value := range current.Extra {
			copy.Extra[key] = append(json.RawMessage(nil), value...)
		}
		existing = &copy
	}
	delete(existing.Extra, "commands")
	a.applyDefaultModelSelection(existing)
	existing.URL = remoteURL
	existing.ContainerID = ""
	existing.ShellContainerID = ""
	if err := a.SetRepo(name, existing); err != nil {
		a.editStatus(ctx, status, fmt.Sprintf("Could not save repository `%s`: `%v`", name, err))
		return false, false
	}
	return true, workspace == "git"
}

// CmdCreate implements /create.
func (a *App) CmdCreate(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	if len(args) < 2 {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/create {name} {remote url}`")
		return err
	}
	name := strings.TrimSpace(args[0])
	remoteURL := strings.TrimSpace(args[1])
	if a.RepoExists(name) {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Repository `%s` already exists.", name))
		return err
	}

	chatID, _ := messageTarget(update)
	status, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Setting up repository `%s`...", name))
	if err != nil {
		return err
	}
	lockCtx, release, err := a.Locks.Acquire(ctx, name)
	if err != nil {
		return err
	}
	defer release()

	if a.RepoExists(name) {
		a.editStatus(lockCtx, status, fmt.Sprintf("Repository `%s` already exists.", name))
		return nil
	}
	ok, hadClone := a.setupRepo(lockCtx, status, name, remoteURL)
	if !ok {
		return nil
	}
	a.RemovePendingPlanButton(lockCtx, chatID)
	if err := a.SetActiveContext(chatID, name); err != nil {
		return err
	}
	state := "initialized"
	if hadClone {
		state = "updated"
	}
	a.editStatus(lockCtx, status, fmt.Sprintf("Repository `%s` %s and set as active context! Containers will start on first use.\nModel configured: `%s`", name, state, a.ModelForRepo(name)))
	return nil
}

// CmdUnion implements /union.
func (a *App) CmdUnion(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	if len(args) < 2 {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/union {name} {src[:dest]}...`")
		return err
	}
	name := strings.TrimSpace(args[0])
	if _, ok := a.safeWorkspacePath(name); !ok {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Invalid union name `%s`.", name))
		return err
	}
	if a.RepoExists(name) {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Repository `%s` already exists.", name))
		return err
	}

	children := make([]state.Child, 0, len(args)-1)
	seenDests := make(map[string]bool)
	for _, raw := range args[1:] {
		child, err := ParseMountSpec(raw)
		if err != nil {
			_, replyErr := a.replyMarkdown(ctx, update, fmt.Sprintf("Invalid child `%s`: `%v`", raw, err))
			return replyErr
		}
		if child.Source == name {
			_, err := a.replyMarkdown(ctx, update, "A union cannot reference itself.")
			return err
		}
		if !a.RepoExists(child.Source) {
			_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Repo or union `%s` not found. Use `/list` to see available contexts.", child.Source))
			return err
		}
		if seenDests[child.Dest] {
			_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Destination `%s` is used more than once.", child.Dest))
			return err
		}
		seenDests[child.Dest] = true
		children = append(children, child)
	}

	repo := &state.Repo{Kind: state.KindUnion, Children: children}
	a.applyDefaultModelSelection(repo)
	if err := a.SetRepo(name, repo); err != nil {
		return err
	}
	if _, err := a.ResolveUnionChildren(name); err != nil {
		if deleteErr := a.DeleteRepo(name); deleteErr != nil {
			a.Logger.Printf("Failed to roll back union %s: %v", name, deleteErr)
		}
		_, replyErr := a.replyMarkdown(ctx, update, fmt.Sprintf("Could not create union `%s`: `%v`", name, err))
		return replyErr
	}
	if err := EnsureContainerDirectory(ctx, a.BaseContainer(), a.repoBasePath(name)); err != nil {
		if deleteErr := a.DeleteRepo(name); deleteErr != nil {
			a.Logger.Printf("Failed to roll back union %s: %v", name, deleteErr)
		}
		_, replyErr := a.replyMarkdown(ctx, update, fmt.Sprintf("Could not prepare union `%s`: `%v`", name, err))
		return replyErr
	}

	chatID, _ := messageTarget(update)
	a.RemovePendingPlanButton(ctx, chatID)
	if err := a.SetActiveContext(chatID, name); err != nil {
		return err
	}
	resolved, _ := a.ResolveUnionChildren(name)
	message := fmt.Sprintf("Union `%s` created and set as active context with %d repository mount(s).\n", name, len(resolved))
	for _, child := range resolved {
		message += fmt.Sprintf("• `%s` → `/workspace/%s`\n", child.Source, child.Dest)
	}
	message += fmt.Sprintf("Model configured: `%s`", a.ModelForRepo(name))
	_, err := a.replyMarkdown(ctx, update, message)
	return err
}

func moveContainerPath(ctx context.Context, container docker.Container, from, to string) error {
	result, err := container.Exec(ctx, docker.ExecOptions{
		Cmd:     []string{"/bin/bash", "-c", "mv -- " + shellQuote(from) + " " + shellQuote(to)},
		Workdir: "/",
	})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		output := strings.TrimSpace(string(result.Output))
		if output == "" {
			output = "unknown error"
		}
		return fmt.Errorf("%s", output)
	}
	return nil
}

func (a *App) invalidateContextContainers(ctx context.Context, name string) {
	repo, ok := a.Repo(name)
	if !ok {
		return
	}
	a.removeRepoContainers(ctx, name, repo)
	if err := a.Store.UpdateRepoContainerIDs(name, "", ""); err != nil {
		a.Logger.Printf("Failed to clear container ids for %s: %v", name, err)
	}
	a.clearRepoPendingPlans(ctx, name)
}

func (a *App) contextsDependingOn(name string) []string {
	seen := make(map[string]bool)
	var result []string
	add := func(contextName string) {
		if contextName == name || seen[contextName] {
			return
		}
		seen[contextName] = true
		result = append(result, contextName)
	}
	for _, contextName := range a.RepoKeys() {
		repo, ok := a.Repo(contextName)
		if !ok {
			continue
		}
		for _, mount := range repo.Mounts {
			if mount == name {
				add(contextName)
				break
			}
		}
		if repo.Kind != state.KindUnion {
			continue
		}
		children, err := a.DescendantRepos(contextName)
		if err != nil {
			a.Logger.Printf("Failed to resolve dependencies of %s: %v", contextName, err)
			continue
		}
		for _, child := range children {
			if child == name {
				add(contextName)
				break
			}
		}
	}
	return result
}

// CmdRename implements /rename.
func (a *App) CmdRename(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	if len(args) < 2 {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/rename {old} {new}`")
		return err
	}
	oldName := strings.TrimSpace(args[0])
	newName := strings.TrimSpace(args[1])
	if _, ok := a.safeWorkspacePath(oldName); !ok {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Invalid context name `%s`.", oldName))
		return err
	}
	if _, ok := a.safeWorkspacePath(newName); !ok {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Invalid context name `%s`.", newName))
		return err
	}
	chatID, _ := messageTarget(update)
	if !a.RepoExists(oldName) {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Repo or union `%s` not found.", oldName))
		return err
	}
	if oldName == newName {
		if err := a.SetActiveContext(chatID, newName); err != nil {
			return err
		}
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("`%s` is already named `%s` and is now the active context.", oldName, newName))
		return err
	}
	if a.RepoExists(newName) {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Repo or union `%s` already exists.", newName))
		return err
	}

	status, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Renaming `%s` to `%s`...", oldName, newName))
	if err != nil {
		return err
	}
	lockCtx, release, err := a.Locks.Acquire(ctx, oldName)
	if err != nil {
		return err
	}
	releaseHeld := release
	defer func() {
		if releaseHeld != nil {
			releaseHeld()
		}
	}()
	if !a.RepoExists(oldName) {
		a.editStatus(lockCtx, status, fmt.Sprintf("Repo or union `%s` not found.", oldName))
		return nil
	}
	if a.RepoExists(newName) {
		a.editStatus(lockCtx, status, fmt.Sprintf("Repo or union `%s` already exists.", newName))
		return nil
	}

	baseContainer := a.BaseContainer()
	oldWorkspacePath := a.repoBasePath(oldName)
	newWorkspacePath := a.repoBasePath(newName)
	workspaceNew, err := InspectWorkspace(lockCtx, baseContainer, newWorkspacePath)
	if err != nil {
		a.editStatus(lockCtx, status, fmt.Sprintf("Could not inspect `%s`: `%v`", newWorkspacePath, err))
		return nil
	}
	if workspaceNew != "missing" {
		a.editStatus(lockCtx, status, fmt.Sprintf("Refusing to rename `%s`: `%s` already exists.", oldName, newWorkspacePath))
		return nil
	}
	oldData := a.opencodeDataPath(oldName)
	newData := a.opencodeDataPath(newName)
	if _, err := os.Stat(newData); err == nil {
		a.editStatus(lockCtx, status, fmt.Sprintf("Refusing to rename `%s`: `%s` already exists.", oldName, newData))
		return nil
	} else if !os.IsNotExist(err) {
		a.editStatus(lockCtx, status, fmt.Sprintf("Could not inspect `%s`: `%v`", newData, err))
		return nil
	}

	repo, _ := a.Repo(oldName)
	a.removeRepoContainers(lockCtx, oldName, repo)

	workspaceOld, _ := InspectWorkspace(lockCtx, baseContainer, oldWorkspacePath)
	workspaceMoved := false
	if workspaceOld != "missing" {
		if err := moveContainerPath(lockCtx, baseContainer, oldWorkspacePath, newWorkspacePath); err != nil {
			a.editStatus(lockCtx, status, fmt.Sprintf("Could not move `%s` to `%s`: `%v`", oldWorkspacePath, newWorkspacePath, err))
			return nil
		}
		workspaceMoved = true
	}
	dataMoved := false
	if _, err := os.Stat(oldData); err == nil {
		if err := os.Rename(oldData, newData); err != nil {
			if workspaceMoved {
				_ = moveContainerPath(lockCtx, baseContainer, newWorkspacePath, oldWorkspacePath)
			}
			a.editStatus(lockCtx, status, fmt.Sprintf("Could not move `%s` to `%s`: `%v`", oldData, newData, err))
			return nil
		}
		dataMoved = true
	} else if !os.IsNotExist(err) {
		if workspaceMoved {
			_ = moveContainerPath(lockCtx, baseContainer, newWorkspacePath, oldWorkspacePath)
		}
		a.editStatus(lockCtx, status, fmt.Sprintf("Could not inspect `%s`: `%v`", oldData, err))
		return nil
	}

	if err := a.Store.RenameRepo(oldName, newName); err != nil {
		if dataMoved {
			_ = os.Rename(newData, oldData)
		}
		if workspaceMoved {
			_ = moveContainerPath(lockCtx, baseContainer, newWorkspacePath, oldWorkspacePath)
		}
		a.editStatus(lockCtx, status, fmt.Sprintf("Could not rename `%s`: `%v`", oldName, err))
		return nil
	}
	if err := a.Store.UpdateRepoContainerIDs(newName, "", ""); err != nil {
		a.Logger.Printf("Failed to clear container ids for %s: %v", newName, err)
	}

	dependents := a.contextsDependingOn(newName)
	releaseHeld()
	releaseHeld = nil
	for _, dependent := range dependents {
		depCtx, depRelease, err := a.Locks.Acquire(ctx, dependent)
		if err != nil {
			a.Logger.Printf("Failed to lock %s after renaming %s: %v", dependent, oldName, err)
			continue
		}
		a.invalidateContextContainers(depCtx, dependent)
		depRelease()
	}

	a.clearRepoPendingPlans(ctx, newName)
	if a.ActiveName(chatID) != newName {
		a.RemovePendingPlanButton(ctx, chatID)
	}
	if err := a.SetActiveContext(chatID, newName); err != nil {
		return err
	}
	message := fmt.Sprintf("Renamed `%s` to `%s` and set it as the active context.\nContainers will start on next use.", oldName, newName)
	if len(dependents) > 0 {
		message += fmt.Sprintf("\nRefreshed %d dependent context(s): %s", len(dependents), quoteList(dependents))
	}
	a.editStatus(ctx, status, message)
	return nil
}

// CmdRestore implements /restore.
func (a *App) CmdRestore(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	if len(args) == 0 {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/restore {name}`")
		return err
	}
	name := strings.TrimSpace(args[0])
	workspacePath, valid := a.safeWorkspacePath(name)
	if !valid {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Invalid repository name `%s`.", name))
		return err
	}
	if a.RepoExists(name) {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Repository `%s` is already configured. Use `/set`.", name))
		return err
	}
	status, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Restoring `%s`...", name))
	if err != nil {
		return err
	}
	lockCtx, release, err := a.Locks.Acquire(ctx, name)
	if err != nil {
		return err
	}
	defer release()
	if a.RepoExists(name) {
		a.editStatus(lockCtx, status, fmt.Sprintf("Repository `%s` is already configured. Use `/set`.", name))
		return nil
	}
	baseContainer := a.BaseContainer()
	workspace, err := InspectWorkspace(lockCtx, baseContainer, workspacePath)
	if err != nil {
		a.editStatus(lockCtx, status, fmt.Sprintf("Could not inspect `%s`: `%v`", workspacePath, err))
		return nil
	}
	problem := ""
	switch workspace {
	case "git":
	case "missing":
		problem = fmt.Sprintf("No checkout named `%s` exists in `%s`. Use `/create` instead.", name, a.Cfg.ReposDir)
	case "empty":
		problem = fmt.Sprintf("Directory `%s` is empty; nothing to restore.", workspacePath)
	case "not-dir":
		problem = fmt.Sprintf("`%s` exists and is not a directory.", workspacePath)
	case "non-git":
		problem = fmt.Sprintf("Directory `%s` is not a git repository; refusing to restore `%s`.", workspacePath, name)
	case "git-locked":
		problem = fmt.Sprintf("`%s` has a stale `index.lock` (another git process may be running). Refusing to restore `%s`.", workspacePath, name)
	default:
		problem = fmt.Sprintf("Directory `%s` is not a git repository; refusing to restore `%s`.", workspacePath, name)
	}
	if problem != "" {
		a.editStatus(lockCtx, status, problem)
		return nil
	}
	remoteResult, _ := RunGit(lockCtx, baseContainer, workspacePath, []string{"config", "--get", "remote.origin.url"}, nil)
	remoteURL := strings.TrimSpace(string(remoteResult.Output))
	if remoteResult.ExitCode != 0 || remoteURL == "" {
		a.editStatus(lockCtx, status, fmt.Sprintf("Existing directory `%s` is a git repository without an `origin` remote. Refusing to restore `%s`.", name, name))
		return nil
	}
	repo := &state.Repo{URL: remoteURL}
	a.applyDefaultModelSelection(repo)
	if err := a.SetRepo(name, repo); err != nil {
		a.editStatus(lockCtx, status, fmt.Sprintf("Could not save repository `%s`: `%v`", name, err))
		return nil
	}
	chatID, _ := messageTarget(update)
	a.RemovePendingPlanButton(lockCtx, chatID)
	if err := a.SetActiveContext(chatID, name); err != nil {
		return err
	}
	a.editStatus(lockCtx, status, fmt.Sprintf("Repository `%s` restored from `%s` and set as active context!\nRemote URL: %s\nModel configured: `%s`",
		name, workspacePath, remoteURL, a.ModelForRepo(name)))
	return nil
}

// CmdSet implements /set.
func (a *App) CmdSet(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	if len(args) == 0 {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/set {name}`")
		return err
	}
	name := strings.TrimSpace(args[0])
	if !a.RepoExists(name) {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Repo `%s` not found. Use `/list` to see available repos.", name))
		return err
	}
	chatID, _ := messageTarget(update)
	if a.ActiveName(chatID) != name {
		a.RemovePendingPlanButton(ctx, chatID)
	}
	if err := a.SetActiveContext(chatID, name); err != nil {
		return err
	}
	_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Active context set to `%s`.", name))
	return err
}

// CmdInfo implements /info.
func (a *App) CmdInfo(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	chatID, _ := messageTarget(update)
	name := a.ActiveRepo(chatID)
	if name == "" {
		_, err := a.replyMarkdown(ctx, update, "No active repository set. Use `/set {name}` or `/create`.")
		return err
	}
	repo, _ := a.Repo(name)
	workerStatus := a.containerStatus(ctx, repo.ContainerID, workerContainerName(name))
	shellStatus := a.containerStatus(ctx, repo.ShellContainerID, shellContainerName(name))
	modelID := a.ModelForRepo(name)
	label := a.Cfg.Catalog.Label(modelID)
	variantLine := ""
	if variant := a.VariantForRepo(name); variant != nil {
		variantLine = fmt.Sprintf("\n**Variant:** `%s`", *variant)
	}
	contextLine := fmt.Sprintf("**Active Context:** `%s`\n", name)
	if repo.Kind == state.KindUnion {
		contextLine += "**Kind:** union\n"
		if resolved, err := a.ResolveUnionChildren(name); err == nil {
			if len(resolved) == 0 {
				contextLine += "**Children:** none\n"
			} else {
				contextLine += "**Children:**\n"
				for _, child := range resolved {
					contextLine += fmt.Sprintf("• `%s` → `/workspace/%s`\n", child.Source, child.Dest)
				}
			}
		}
	} else {
		contextLine += fmt.Sprintf("**Remote URL:** %s\n", repo.URL)
	}
	message := fmt.Sprintf("%s**Worker Status:** `%s`\n**Shell Status:** `%s`\n**Model:** %s (`%s`)%s",
		contextLine, workerStatus, shellStatus, label, modelID, variantLine)
	_, err := a.replyMarkdown(ctx, update, message)
	return err
}

func (a *App) containerStatus(ctx context.Context, id, name string) string {
	reference := id
	if reference == "" {
		reference = name
	}
	container, err := a.Docker.GetContainer(ctx, reference)
	if err != nil {
		if errors.Is(err, docker.ErrNotFound) {
			return "Container Not Found"
		}
		return "Unknown"
	}
	status, err := container.Status(ctx)
	if err != nil {
		return "Unknown"
	}
	return status
}

// CmdList implements /list.
func (a *App) CmdList(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	names := a.RepoKeys()
	if len(names) == 0 {
		_, err := a.replyMarkdown(ctx, update, "No repositories configured yet. Use `/create`.")
		return err
	}
	chatID, _ := messageTarget(update)
	current := a.ActiveName(chatID)
	lines := []string{"**Configured Repositories:**\n"}
	for _, name := range names {
		repo, _ := a.Repo(name)
		prefix := "• "
		if name == current {
			prefix = "👉 "
		}
		description := repo.URL
		if repo.Kind == state.KindUnion {
			description = fmt.Sprintf("union of %d child context(s)", len(repo.Children))
		}
		lines = append(lines, fmt.Sprintf("%s`%s`: %s", prefix, name, description))
	}
	_, err := a.replyMarkdown(ctx, update, strings.Join(lines, "\n"))
	return err
}

func (a *App) safeWorkspacePath(name string) (string, bool) {
	workspace := a.repoBasePath(name)
	normalized := path.Clean(workspace)
	base := path.Base(normalized)
	if path.Dir(normalized) != path.Clean(a.Cfg.ReposDir) || base == "" || base == "." || base == ".." {
		return "", false
	}
	return normalized, true
}

func (a *App) changeMount(ctx context.Context, update *telegram.Update, mount string, adding bool) error {
	chatID, _ := messageTarget(update)
	active := a.ActiveName(chatID)
	if active == "" {
		_, err := a.replyMarkdown(ctx, update, config.NoActiveRepoMessage)
		return err
	}
	if _, ok := a.safeWorkspacePath(mount); !ok {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Invalid repository name `%s`.", mount))
		return err
	}
	if adding {
		if mount == active {
			_, err := a.replyMarkdown(ctx, update, "Cannot mount the active repository onto itself.")
			return err
		}
		if !a.RepoExists(mount) {
			_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Repo `%s` not found. Use `/list` to see available repos.", mount))
			return err
		}
	}

	lockCtx, release, err := a.Locks.Acquire(ctx, active)
	if err != nil {
		return err
	}
	defer release()

	repo, ok := a.Repo(active)
	if !ok {
		_, err := a.replyMarkdown(lockCtx, update, config.NoActiveRepoMessage)
		return err
	}
	oldMounts := append([]string(nil), repo.Mounts...)
	hasMount := false
	for _, existing := range oldMounts {
		if existing == mount {
			hasMount = true
			break
		}
	}
	if adding && hasMount {
		_, err := a.replyMarkdown(lockCtx, update, fmt.Sprintf("Repo `%s` is already mounted at `%s/%s` in `%s`.", mount, config.MountDir, mount, active))
		return err
	}
	if !adding && !hasMount {
		_, err := a.replyMarkdown(lockCtx, update, fmt.Sprintf("Repo `%s` is not mounted in `%s`.", mount, active))
		return err
	}

	newMounts := append([]string(nil), oldMounts...)
	statusText := fmt.Sprintf("Mounting `%s` into `%s`...", mount, active)
	if adding {
		newMounts = append(newMounts, mount)
	} else {
		statusText = fmt.Sprintf("Unmounting `%s` from `%s`...", mount, active)
		filtered := newMounts[:0]
		for _, existing := range newMounts {
			if existing != mount {
				filtered = append(filtered, existing)
			}
		}
		newMounts = filtered
	}
	status, err := a.replyMarkdown(lockCtx, update, statusText)
	if err != nil {
		return err
	}
	repo.Mounts = newMounts
	if err := a.SetRepo(active, repo); err != nil {
		return err
	}
	if _, err := a.recreateRepoContainers(lockCtx, active); err != nil {
		action := "unmounting"
		if adding {
			action = "mounting"
		}
		a.Logger.Printf("Error %s %s: %v", action, mount, err)
		repo.Mounts = oldMounts
		if rollbackErr := a.SetRepo(active, repo); rollbackErr != nil {
			a.Logger.Printf("Failed to roll back mounts for %s: %v", active, rollbackErr)
		}
		a.editStatus(lockCtx, status, fmt.Sprintf("Failed to %s `%s`: `%v`", map[bool]string{true: "mount", false: "unmount"}[adding], mount, err))
		return nil
	}
	a.clearRepoPendingPlans(lockCtx, active)
	if adding {
		a.editStatus(lockCtx, status, fmt.Sprintf("Mounted `%s` at `%s/%s` in `%s`.", mount, config.MountDir, mount, active))
	} else {
		a.editStatus(lockCtx, status, fmt.Sprintf("Unmounted `%s` from `%s`.", mount, active))
	}
	return nil
}

// CmdMount implements /mount.
func (a *App) CmdMount(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	if len(args) == 0 {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/mount {name}`")
		return err
	}
	return a.changeMount(ctx, update, strings.TrimSpace(args[0]), true)
}

// CmdUnmount implements /unmount.
func (a *App) CmdUnmount(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	if len(args) == 0 {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/unmount {name}`")
		return err
	}
	return a.changeMount(ctx, update, strings.TrimSpace(args[0]), false)
}

// stopRepo removes a repository's containers while keeping its state.
func (a *App) stopRepo(ctx context.Context, name string) (bool, error) {
	repo, ok := a.Repo(name)
	if !ok {
		return false, nil
	}
	a.removeRepoContainers(ctx, name, repo)
	if err := a.Store.UpdateRepoContainerIDs(name, "", ""); err != nil {
		return true, err
	}
	a.clearRepoPendingPlans(ctx, name)
	return true, nil
}

// CmdStop implements /stop.
func (a *App) CmdStop(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	if len(args) == 0 {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/stop {name}`")
		return err
	}
	name := strings.TrimSpace(args[0])
	if !a.RepoExists(name) {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Repo `%s` does not exist.", name))
		return err
	}
	status, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Stopping `%s`...", name))
	if err != nil {
		return err
	}
	lockCtx, release, err := a.Locks.Acquire(ctx, name)
	if err != nil {
		return err
	}
	defer release()
	existed, err := a.stopRepo(lockCtx, name)
	if !existed {
		a.editStatus(lockCtx, status, fmt.Sprintf("Repo `%s` does not exist.", name))
		return nil
	}
	if err != nil {
		return err
	}
	a.editStatus(lockCtx, status, fmt.Sprintf("Stopped `%s`: containers removed, repository state kept.", name))
	return nil
}

// CmdStopAll implements /stopall.
func (a *App) CmdStopAll(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	names := a.RepoKeys()
	if len(names) == 0 {
		_, err := a.replyMarkdown(ctx, update, "No repositories configured yet. Use `/create`.")
		return err
	}
	total := len(names)
	status, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Stopping all %d repositories...", total))
	if err != nil {
		return err
	}
	var stopped, failed, skipped []string
	for index, name := range names {
		if !a.RepoExists(name) {
			skipped = append(skipped, name)
			continue
		}
		a.editStatus(ctx, status, fmt.Sprintf("Stopping `%s` (%d/%d)...", name, index+1, total))
		lockCtx, release, err := a.Locks.Acquire(ctx, name)
		if err != nil {
			failed = append(failed, name)
			continue
		}
		existed, stopErr := a.stopRepo(lockCtx, name)
		release()
		switch {
		case !existed:
			skipped = append(skipped, name)
		case stopErr != nil:
			failed = append(failed, name)
		default:
			stopped = append(stopped, name)
		}
	}
	summary := fmt.Sprintf("Stopped %d/%d repositories.", len(stopped), total)
	if len(failed) > 0 {
		summary += "\nFailed: " + quoteList(failed)
	}
	if len(skipped) > 0 {
		summary += "\nSkipped (no longer configured): " + quoteList(skipped)
	}
	a.editStatus(ctx, status, summary)
	return nil
}

func (a *App) unpushedChanges(ctx context.Context, shell docker.Container, workspacePath string) string {
	run := func(args []string) docker.ExecResult {
		result, _ := RunGit(ctx, shell, workspacePath, args, nil)
		return result
	}
	status := run([]string{"status", "--porcelain"})
	if status.ExitCode != 0 {
		return "could not read the working tree status"
	}
	if strings.TrimSpace(string(status.Output)) != "" {
		return "the working tree has uncommitted or untracked changes"
	}
	remotes := run([]string{"remote"})
	if remotes.ExitCode != 0 || strings.TrimSpace(string(remotes.Output)) == "" {
		return "the repository has no remote to verify pushed changes against"
	}
	unpushed := run([]string{"rev-list", "--count", "HEAD", "--not", "--remotes"})
	if unpushed.ExitCode != 0 {
		return "could not compare the checkout with its remote"
	}
	var count int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(unpushed.Output)), "%d", &count); err != nil {
		return "could not compare the checkout with its remote"
	}
	if count != 0 {
		return fmt.Sprintf("%d commit(s) have not been pushed", count)
	}
	return ""
}

// CmdPurge implements /purge.
func (a *App) CmdPurge(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	if len(args) == 0 {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/purge {name}`")
		return err
	}
	name := strings.TrimSpace(args[0])
	workspacePath, ok := a.safeWorkspacePath(name)
	if !ok {
		_, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Refusing to purge `%s`: the name does not map to a repository directory.", name))
		return err
	}
	status, err := a.replyMarkdown(ctx, update, fmt.Sprintf("Purging `%s`...", name))
	if err != nil {
		return err
	}
	lockCtx, release, err := a.Locks.Acquire(ctx, name)
	if err != nil {
		return err
	}
	defer release()
	repo, hadRepo := a.Repo(name)
	isUnion := hadRepo && repo.Kind == state.KindUnion
	baseContainer := a.BaseContainer()
	workspace, _ := InspectWorkspace(lockCtx, baseContainer, workspacePath)
	if workspace == "missing" && !hadRepo {
		a.editStatus(lockCtx, status, fmt.Sprintf("No checkout named `%s` exists to purge.", name))
		return nil
	}
	if !isUnion {
		if workspace == "non-git" || workspace == "git-locked" {
			reason := "it is not a git repository"
			if workspace == "git-locked" {
				reason = "it has a stale `index.lock`"
			}
			a.editStatus(lockCtx, status, fmt.Sprintf("Refusing to purge `%s`: %s, so unpushed changes cannot be verified.", name, reason))
			return nil
		}
		if workspace == "not-dir" {
			a.editStatus(lockCtx, status, fmt.Sprintf("Refusing to purge `%s`: `%s` exists and is not a directory.", name, workspacePath))
			return nil
		}
		if workspace == "git" {
			if reason := a.unpushedChanges(lockCtx, baseContainer, workspacePath); reason != "" {
				a.editStatus(lockCtx, status, fmt.Sprintf("Refusing to purge `%s`: %s.", name, reason))
				return nil
			}
		}
	}
	if hadRepo {
		a.removeRepoContainers(lockCtx, name, repo)
	}
	if workspace != "missing" {
		result, err := baseContainer.Exec(lockCtx, docker.ExecOptions{
			Cmd:     []string{"/bin/bash", "-c", "rm -rf -- " + shellQuote(workspacePath)},
			Workdir: "/",
		})
		if err != nil || result.ExitCode != 0 {
			output := string(result.Output)
			a.editStatus(lockCtx, status, fmt.Sprintf("Could not remove `%s`:\n%s", workspacePath, opencode.FormatUntrustedOutput(output, 2000)))
			return nil
		}
	}
	if err := a.forgetRepo(lockCtx, name); err != nil {
		a.editStatus(lockCtx, status, fmt.Sprintf("Could not remove state for `%s`: `%v`", name, err))
		return nil
	}
	switch {
	case isUnion:
		a.editStatus(lockCtx, status, fmt.Sprintf("Union `%s` was removed; its child repositories were left untouched.", name))
	case !hadRepo:
		a.editStatus(lockCtx, status, fmt.Sprintf("Checkout `%s` was purged from disk.", name))
	case workspace == "missing":
		a.editStatus(lockCtx, status, fmt.Sprintf("Repository `%s` had no checkout left on disk; its containers and state were removed.", name))
	default:
		a.editStatus(lockCtx, status, fmt.Sprintf("Repository `%s` was purged from disk and its containers removed.", name))
	}
	return nil
}

func quoteList(names []string) string {
	quoted := make([]string, len(names))
	for index, name := range names {
		quoted[index] = "`" + name + "`"
	}
	return strings.Join(quoted, ", ")
}

var ulCaptionPattern = regexp.MustCompile(`(?is)^/ul(?:@\w+)?(?:\s+(.*))?$`)

func defaultUploadName(message *telegram.Message, attachment *telegram.Attachment) string {
	extension := ""
	switch {
	case len(message.Photo) > 0:
		extension = ".jpg"
	case message.Video != nil:
		extension = ".mp4"
	case message.Audio != nil:
		extension = ".mp3"
	case message.Voice != nil:
		extension = ".ogg"
	case message.VideoNote != nil:
		extension = ".mp4"
	case message.Animation != nil:
		extension = ".mp4"
	case message.Sticker != nil:
		extension = ".webp"
	}
	if extension == "" && attachment != nil && attachment.MimeType != "" {
		extensions, _ := mime.ExtensionsByType(attachment.MimeType)
		if len(extensions) > 0 {
			extension = extensions[0]
		}
	}
	return TelegramUploadName(extension)
}

func attachmentAndName(message *telegram.Message) (*telegram.Attachment, string) {
	var attachment *telegram.Attachment
	switch {
	case message.Document != nil:
		attachment = message.Document
	case message.Video != nil:
		attachment = message.Video
	case message.Audio != nil:
		attachment = message.Audio
	case message.Voice != nil:
		attachment = message.Voice
	case message.VideoNote != nil:
		attachment = message.VideoNote
	case message.Animation != nil:
		attachment = message.Animation
	case message.Sticker != nil:
		attachment = message.Sticker
	case len(message.Photo) > 0:
		last := message.Photo[len(message.Photo)-1]
		attachment = &telegram.Attachment{FileID: last.FileID}
	}
	if attachment == nil {
		return nil, ""
	}
	name := attachment.FileName
	if name == "" {
		name = defaultUploadName(message, attachment)
	}
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		name = defaultUploadName(message, attachment)
	}
	return attachment, name
}

func uploadPathFromMessage(message *telegram.Message, args []string) string {
	if message.Caption != "" {
		match := ulCaptionPattern.FindStringSubmatch(strings.TrimSpace(message.Caption))
		if match != nil {
			return strings.TrimSpace(match[1])
		}
		return ""
	}
	return strings.TrimSpace(strings.Join(args, " "))
}

func (a *App) resolveUploadTarget(rawPath, existingKind, originalName string) (string, string, string) {
	trimmed := strings.TrimSpace(rawPath)
	wantsDirectory := strings.HasSuffix(trimmed, "/") || strings.HasSuffix(trimmed, "\\")
	resolved := a.ResolveShellPath(trimmed)
	if wantsDirectory && existingKind == "file" {
		return "", "", fmt.Sprintf("`%s` exists and is not a directory.", resolved)
	}
	if wantsDirectory || existingKind == "dir" {
		return resolved, originalName, ""
	}
	parent := path.Dir(resolved)
	if parent == "" {
		parent = "/"
	}
	filename := path.Base(resolved)
	if filename == "" || filename == "." || filename == ".." {
		return "", "", fmt.Sprintf("Invalid upload path `%s`.", resolved)
	}
	return parent, filename, ""
}

// CmdUL implements /ul and attachment captions.
func (a *App) CmdUL(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) || update.Message == nil {
		return nil
	}
	message := update.Message
	rawPath := uploadPathFromMessage(message, args)
	attachment, originalName := attachmentAndName(message)
	if attachment == nil {
		_, err := a.replyMarkdown(ctx, update, "Usage: attach a file with the caption `/ul {path}`.")
		return err
	}
	if rawPath == "" {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/ul {path}` (absolute or relative to /workspace)")
		return err
	}
	chatID, _ := messageTarget(update)
	name := a.ActiveRepo(chatID)
	if name == "" {
		_, err := a.replyMarkdown(ctx, update, config.NoActiveRepoMessage)
		return err
	}
	lockCtx, release, err := a.Locks.Acquire(ctx, name)
	if err != nil {
		return err
	}
	defer release()
	status, err := a.replyMarkdown(lockCtx, update, fmt.Sprintf("Preparing upload to `%s`...", name))
	if err != nil {
		return err
	}
	shell, err := a.GetShellContainer(lockCtx, name)
	if err != nil || shell == nil {
		a.editStatus(lockCtx, status, fmt.Sprintf("Shell container for `%s` is not available.", name))
		return nil
	}
	resolved := a.ResolveShellPath(rawPath)
	kind, err := DescribeContainerPath(lockCtx, shell, resolved)
	if err != nil {
		a.reportStatus(lockCtx, update, status, fmt.Sprintf("Failed to upload `%s`: `%v`", rawPath, err))
		return nil
	}
	targetDir, filename, problem := a.resolveUploadTarget(rawPath, kind, originalName)
	if problem != "" {
		a.editStatus(lockCtx, status, problem)
		return nil
	}
	if err := EnsureContainerDirectory(lockCtx, shell, targetDir); err != nil {
		a.reportStatus(lockCtx, update, status, fmt.Sprintf("Failed to upload `%s`: `%v`", rawPath, err))
		return nil
	}
	data, _, err := a.Telegram.GetFileBytes(lockCtx, attachment.FileID)
	if err != nil {
		a.reportStatus(lockCtx, update, status, fmt.Sprintf("Failed to upload `%s`: `%v`", rawPath, err))
		return nil
	}
	if err := CopyToContainer(lockCtx, shell, data, filename, targetDir); err != nil {
		a.reportStatus(lockCtx, update, status, fmt.Sprintf("Failed to upload `%s`: `%v`", rawPath, err))
		return nil
	}
	destination := path.Join(targetDir, filename)
	a.editStatus(lockCtx, status, fmt.Sprintf("Uploaded `%s` to `%s` (%s bytes).", filename, destination, commaInt(len(data))))
	return nil
}

func (a *App) reportStatus(ctx context.Context, update *telegram.Update, status *telegram.Message, text string) {
	if status != nil {
		if err := a.Telegram.EditMessageText(ctx, status.ChatID, status.ID, text, telegram.SendOptions{Markdown: true}); err == nil {
			return
		}
	}
	if _, err := a.replyMarkdown(ctx, update, text); err != nil {
		a.Logger.Printf("Could not report status to the chat: %v", err)
	}
}

// CmdDL implements /dl.
func (a *App) CmdDL(ctx context.Context, update *telegram.Update, args []string) error {
	if !a.Authorized(update) {
		return nil
	}
	if len(args) == 0 {
		_, err := a.replyMarkdown(ctx, update, "Usage: `/dl {path}` (absolute or relative to /workspace)")
		return err
	}
	rawPath := strings.TrimSpace(strings.Join(args, " "))
	chatID, _ := messageTarget(update)
	name := a.ActiveRepo(chatID)
	if name == "" {
		_, err := a.replyMarkdown(ctx, update, config.NoActiveRepoMessage)
		return err
	}
	lockCtx, release, err := a.Locks.Acquire(ctx, name)
	if err != nil {
		return err
	}
	defer release()
	shell, err := a.GetShellContainer(lockCtx, name)
	if err != nil || shell == nil {
		_, replyErr := a.replyMarkdown(lockCtx, update, fmt.Sprintf("Shell container for `%s` is not available.", name))
		return replyErr
	}
	filePath := a.ResolveShellPath(rawPath)
	_ = a.Telegram.SendChatAction(lockCtx, chatID, "upload_document")
	kind, err := DescribeContainerPath(lockCtx, shell, filePath)
	if err != nil {
		_, err := a.replyMarkdown(lockCtx, update, fmt.Sprintf("Could not inspect `%s`: `%v`", filePath, err))
		return err
	}
	if kind == "" {
		_, err := a.replyMarkdown(lockCtx, update, fmt.Sprintf("Path `%s` does not exist in repository `%s`.", filePath, name))
		return err
	}
	status, err := a.replyMarkdown(lockCtx, update, fmt.Sprintf("Packaging `%s`...", filePath))
	if err != nil {
		return err
	}
	var payload []byte
	var downloadName, caption string
	if kind == "file" {
		payload, err = ReadFileFromContainer(lockCtx, shell, filePath)
		if err != nil {
			a.reportStatus(lockCtx, update, status, fmt.Sprintf("Failed to send `%s`: `%v`", filePath, err))
			return nil
		}
		if len(payload) > config.MaxUploadBytes {
			a.editStatus(lockCtx, status, fmt.Sprintf("`%s` is %s bytes, which exceeds the %d MB Telegram limit.", filePath, commaInt(len(payload)), config.MaxUploadBytes/(1024*1024)))
			return nil
		}
		downloadName = path.Base(filePath)
		if downloadName == "" || downloadName == "." || downloadName == "/" {
			downloadName = name + ".txt"
		}
		caption = fmt.Sprintf("`%s` (%s bytes)", filePath, commaInt(len(payload)))
	} else {
		payload, err = TarDirectoryInContainer(lockCtx, shell, filePath)
		if err != nil {
			a.reportStatus(lockCtx, update, status, fmt.Sprintf("Failed to send `%s`: `%v`", filePath, err))
			return nil
		}
		base := path.Base(strings.TrimRight(filePath, "/"))
		if base == "" || base == "." || base == "/" {
			base = name
		}
		downloadName = base + ".tar.gz"
		caption = fmt.Sprintf("Directory `%s` compressed (%s bytes)", filePath, commaInt(len(payload)))
	}
	if _, err := a.Telegram.SendDocument(lockCtx, chatID, downloadName, payload, caption, telegram.SendOptions{Markdown: true, ReplyTo: update.Message.ID}); err != nil {
		a.reportStatus(lockCtx, update, status, fmt.Sprintf("Failed to send `%s`: `%v`", filePath, err))
		return nil
	}
	a.DeleteMessageBestEffort(lockCtx, status.ChatID, status.ID)
	return nil
}
