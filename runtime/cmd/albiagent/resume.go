package main

import (
	"github.com/mzyas/albiagent/runtime/internal/server"
	"github.com/mzyas/albiagent/runtime/internal/store"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

// ChooseSession resolves --resume <id> or --continue against SessionStore.
func ChooseSession(st *store.SessionStore, continueLast bool, resumeID *string, cwd string) (*store.LoadedSession, string, error) {
	if resumeID != nil {
		loaded, err := st.Load(*resumeID)
		if err != nil {
			return nil, "", err
		}
		return &loaded, "", nil
	}
	if !continueLast {
		return nil, "", nil
	}
	latest, err := st.Latest(cwd)
	if err != nil {
		return nil, "", err
	}
	if latest == nil {
		return nil, "no earlier session in this directory; starting a new one", nil
	}
	loaded, err := st.Load(latest.ID)
	if err != nil {
		return nil, "", err
	}
	return &loaded, "", nil
}

// ResumeChoice picks the provider and optional pinned model for a resumed session.
func ResumeChoice(
	meta store.SessionMeta,
	registry types.ProviderLookup,
	fallback string,
	explicitProvider string,
	explicitModel string,
) (provider, model, note string) {
	return server.ResumeChoice(meta, registry, fallback, explicitProvider, explicitModel)
}
