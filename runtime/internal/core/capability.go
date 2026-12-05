package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// CapabilityPack bundles domain tools, prompt guidance, shared resources, and cleanup.
type CapabilityPack struct {
	ID          string
	Description string
	Tools       []*Tool
	Prompt      string
	Resources   map[string]any
	Dispose     func(ctx context.Context) error
}

type toolEntry struct {
	tool  *Tool
	owner string // empty string means standalone
}

// ToolRegistry atomically manages standalone tools and mounted capability packs.
// Failed mutations never leave partial state.
type ToolRegistry struct {
	mu         sync.RWMutex
	standalone map[string]*Tool
	standOrder []string
	packs      map[string]*CapabilityPack
	packOrder  []string
	index      map[string]toolEntry
	indexOrder []string
}

// NewToolRegistry creates a ToolRegistry and atomically loads initial tools and packs.
func NewToolRegistry(tools []*Tool, packs []*CapabilityPack) (*ToolRegistry, error) {
	r := &ToolRegistry{
		standalone: make(map[string]*Tool),
		packs:      make(map[string]*CapabilityPack),
		index:      make(map[string]toolEntry),
	}
	if len(tools) > 0 {
		if err := r.ReplaceStandalone(tools); err != nil {
			return nil, err
		}
	}
	for _, p := range packs {
		if err := r.Mount(p); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *ToolRegistry) AddTool(tool *Tool) error {
	if tool == nil || tool.Name == "" {
		return fmt.Errorf("Tool name must not be empty.")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.index[tool.Name]; ok {
		return fmt.Errorf("Tool %q conflicts with %s.", tool.Name, ownerLabel(existing.owner))
	}
	r.standalone[tool.Name] = tool
	r.standOrder = append(r.standOrder, tool.Name)
	r.index[tool.Name] = toolEntry{tool: tool, owner: ""}
	r.indexOrder = append(r.indexOrder, tool.Name)
	return nil
}

func (r *ToolRegistry) RemoveTool(name string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	existing, ok := r.index[name]
	if !ok {
		return false, nil
	}
	if existing.owner != "" {
		return false, fmt.Errorf("Tool %q belongs to capability pack %q and cannot be removed alone.", name, existing.owner)
	}
	delete(r.standalone, name)
	delete(r.index, name)
	r.standOrder = slices.DeleteFunc(r.standOrder, func(s string) bool { return s == name })
	r.indexOrder = slices.DeleteFunc(r.indexOrder, func(s string) bool { return s == name })
	return true, nil
}

func (r *ToolRegistry) ReplaceStandalone(tools []*Tool) error {
	seen := make(map[string]struct{}, len(tools))
	for _, t := range tools {
		if t == nil || t.Name == "" {
			return fmt.Errorf("Tool name must not be empty.")
		}
		if _, dup := seen[t.Name]; dup {
			return fmt.Errorf("Duplicate standalone tool %q.", t.Name)
		}
		seen[t.Name] = struct{}{}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range tools {
		if existing, ok := r.index[t.Name]; ok && existing.owner != "" {
			return fmt.Errorf("Tool %q conflicts with capability pack %q.", t.Name, existing.owner)
		}
	}
	for _, oldName := range r.standOrder {
		delete(r.index, oldName)
		r.indexOrder = slices.DeleteFunc(r.indexOrder, func(s string) bool { return s == oldName })
	}
	r.standalone = make(map[string]*Tool, len(tools))
	r.standOrder = make([]string, 0, len(tools))
	for _, t := range tools {
		r.standalone[t.Name] = t
		r.standOrder = append(r.standOrder, t.Name)
		r.index[t.Name] = toolEntry{tool: t, owner: ""}
		r.indexOrder = append(r.indexOrder, t.Name)
	}
	return nil
}

func (r *ToolRegistry) Mount(pack *CapabilityPack) error {
	if pack == nil || pack.ID == "" {
		return fmt.Errorf("Capability pack id must not be empty.")
	}
	seen := make(map[string]struct{}, len(pack.Tools))
	for _, t := range pack.Tools {
		if t == nil || t.Name == "" {
			return fmt.Errorf("Capability pack %q contains a tool with an empty name.", pack.ID)
		}
		if _, dup := seen[t.Name]; dup {
			return fmt.Errorf("Capability pack %q defines duplicate tool %q.", pack.ID, t.Name)
		}
		seen[t.Name] = struct{}{}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.packs[pack.ID]; exists {
		return fmt.Errorf("Capability pack %q is already mounted.", pack.ID)
	}
	for _, t := range pack.Tools {
		if existing, ok := r.index[t.Name]; ok {
			return fmt.Errorf("Tool %q from pack %q conflicts with %s.", t.Name, pack.ID, ownerLabel(existing.owner))
		}
	}
	r.packs[pack.ID] = pack
	r.packOrder = append(r.packOrder, pack.ID)
	for _, t := range pack.Tools {
		r.index[t.Name] = toolEntry{tool: t, owner: pack.ID}
		r.indexOrder = append(r.indexOrder, t.Name)
	}
	return nil
}

func (r *ToolRegistry) Unmount(ctx context.Context, packID string) (bool, error) {
	r.mu.Lock()
	pack, ok := r.packs[packID]
	if !ok {
		r.mu.Unlock()
		return false, nil
	}
	delete(r.packs, packID)
	r.packOrder = slices.DeleteFunc(r.packOrder, func(s string) bool { return s == packID })
	for _, t := range pack.Tools {
		if entry, exists := r.index[t.Name]; exists && entry.owner == packID {
			delete(r.index, t.Name)
			r.indexOrder = slices.DeleteFunc(r.indexOrder, func(s string) bool { return s == t.Name })
		}
	}
	r.mu.Unlock()

	if pack.Dispose != nil {
		if err := pack.Dispose(ctx); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (r *ToolRegistry) Get(name string) (*Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.index[name]
	return e.tool, ok
}

func (r *ToolRegistry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.index[name]
	return ok
}

func (r *ToolRegistry) List() []*Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Tool, 0, len(r.indexOrder))
	for _, name := range r.indexOrder {
		if e, ok := r.index[name]; ok {
			out = append(out, e.tool)
		}
	}
	return out
}

func (r *ToolRegistry) Specs() []types.ToolSpec {
	list := r.List()
	specs := make([]types.ToolSpec, len(list))
	for i, t := range list {
		specs[i] = ToSpec(t)
	}
	return specs
}

func (r *ToolRegistry) PackIDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.packOrder)
}

func (r *ToolRegistry) Prompts() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for _, id := range r.packOrder {
		if p, ok := r.packs[id]; ok {
			trimmed := strings.TrimSpace(p.Prompt)
			if trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func (r *ToolRegistry) Resources(base map[string]any) map[string]any {
	r.mu.RLock()
	defer r.mu.RUnlock()
	merged := make(map[string]any, len(base))
	for k, v := range base {
		merged[k] = v
	}
	for _, id := range r.packOrder {
		if p, ok := r.packs[id]; ok {
			for k, v := range p.Resources {
				merged[k] = v
			}
		}
	}
	return merged
}

func ownerLabel(owner string) string {
	if owner == "" {
		return "existing standalone tool"
	}
	return fmt.Sprintf("tool from capability pack %q", owner)
}
