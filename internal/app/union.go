package app

import (
	"fmt"
	"path"
	"strings"

	"opencodebot/internal/state"
)

// resolvedChild is a concrete repository checkout and its union mount path,
// relative to /workspace.
type resolvedChild struct {
	Source string
	Dest   string
}

// ParseMountSpec splits a union child spec of the form "src[:dest]".
func ParseMountSpec(spec string) (state.Child, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return state.Child{}, fmt.Errorf("empty child spec")
	}
	source, dest, hasDest := strings.Cut(spec, ":")
	source = strings.TrimSpace(source)
	if source == "" {
		return state.Child{}, fmt.Errorf("missing source in `%s`", spec)
	}
	if !hasDest {
		dest = source
	}
	cleaned, ok := state.CleanChildDest(dest)
	if !ok {
		return state.Child{}, fmt.Errorf("invalid destination `%s` in `%s`", dest, spec)
	}
	return state.Child{Source: source, Dest: cleaned}, nil
}

// ResolveUnionChildren flattens a union into its concrete repository checkouts.
func (a *App) ResolveUnionChildren(name string) ([]resolvedChild, error) {
	return a.resolveUnionChildren(name, "", map[string]bool{})
}

func (a *App) resolveUnionChildren(name, prefix string, visiting map[string]bool) ([]resolvedChild, error) {
	if visiting[name] {
		return nil, fmt.Errorf("union `%s` references itself", name)
	}
	visiting[name] = true
	defer delete(visiting, name)

	repo, ok := a.Repo(name)
	if !ok {
		return nil, fmt.Errorf("`%s` not found", name)
	}
	if repo.Kind != state.KindUnion {
		if prefix == "" {
			return nil, fmt.Errorf("`%s` is not a union", name)
		}
		return []resolvedChild{{Source: name, Dest: prefix}}, nil
	}

	var result []resolvedChild
	seen := make(map[string]bool)
	for _, child := range repo.Children {
		dest := path.Join(prefix, child.Dest)
		childRepo, ok := a.Repo(child.Source)
		if !ok {
			return nil, fmt.Errorf("child `%s` of union `%s` not found", child.Source, name)
		}
		var resolved []resolvedChild
		if childRepo.Kind == state.KindUnion {
			nested, err := a.resolveUnionChildren(child.Source, dest, visiting)
			if err != nil {
				return nil, err
			}
			resolved = nested
		} else {
			resolved = []resolvedChild{{Source: child.Source, Dest: dest}}
		}
		for _, item := range resolved {
			if seen[item.Dest] {
				return nil, fmt.Errorf("destination `%s` is used more than once in union `%s`", item.Dest, name)
			}
			seen[item.Dest] = true
			result = append(result, item)
		}
	}
	return result, nil
}

// DescendantRepos returns the concrete repositories of a context in order.
func (a *App) DescendantRepos(name string) ([]string, error) {
	repo, ok := a.Repo(name)
	if !ok {
		return nil, fmt.Errorf("`%s` not found", name)
	}
	if repo.Kind != state.KindUnion {
		return []string{name}, nil
	}
	children, err := a.ResolveUnionChildren(name)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	result := make([]string, 0, len(children))
	for _, child := range children {
		if seen[child.Source] {
			continue
		}
		seen[child.Source] = true
		result = append(result, child.Source)
	}
	return result, nil
}
