package ui

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/faberops/faber/internal/operator/memory"
	"github.com/faberops/faber/internal/store"
)

// MemoryListResponse is returned by GET /api/v1/memory.
type MemoryListResponse struct {
	Enabled bool                `json:"enabled"`
	Entries []store.MemoryEntry `json:"entries"`
}

// MemoryDeleteResponse is returned by DELETE /api/v1/memory/{id}.
type MemoryDeleteResponse struct {
	Status string `json:"status"`
	ID     string `json:"id"`
}

func (s *Server) handleListMemory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ns := strings.TrimSpace(q.Get("namespace"))
	queryText := strings.TrimSpace(q.Get("q"))
	automation := strings.TrimSpace(q.Get("automation"))
	rawTier := strings.TrimSpace(q.Get("tier"))

	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "automations", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	var tier store.MemoryTier
	if rawTier != "" {
		parsed, err := store.ParseMemoryTier(rawTier)
		if err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		tier = parsed
	}

	includeBronze := true
	if rawInc := strings.TrimSpace(q.Get("includeBronze")); rawInc != "" {
		parsed, err := strconv.ParseBool(rawInc)
		if err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "includeBronze must be a boolean"})
			return
		}
		includeBronze = parsed
	}

	limit := 100
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > 500 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be an integer between 1 and 500"})
			return
		}
		limit = parsed
	}

	restrictNS := len(s.watchNamespaces) > 0 || ns != ""
	allowedNS := make([]string, 0, len(targetNS))
	allowedSet := make(map[string]struct{}, len(targetNS))
	for _, n := range targetNS {
		if n != "" {
			if _, ok := allowedSet[n]; !ok {
				allowedSet[n] = struct{}{}
				allowedNS = append(allowedNS, n)
			}
		}
	}
	sort.Strings(allowedNS)

	if restrictNS && len(allowedNS) == 0 {
		s.writeJSON(w, http.StatusOK, MemoryListResponse{
			Enabled: s.memoryEnabled,
			Entries: []store.MemoryEntry{},
		})
		return
	}

	if queryText != "" {
		searchNamespaces := allowedNS
		if !restrictNS {
			// Cluster-wide search: discover tenant namespaces from stored entries
			// so each FTS5/tsvector query stays strictly partitioned by tenant_namespace.
			all, err := s.store.ListMemoryEntries(r.Context(), store.MemoryListFilter{
				AutomationName: automation,
				Tier:           tier,
				Limit:          500,
			})
			if err != nil {
				s.logger.Error("list memory namespaces for search failed", slog.Any("error", err))
				s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to search operational memory"})
				return
			}
			nsSet := make(map[string]struct{})
			for _, e := range all {
				if e.TenantNamespace != "" {
					nsSet[e.TenantNamespace] = struct{}{}
				}
			}
			searchNamespaces = make([]string, 0, len(nsSet))
			for tenantNS := range nsSet {
				searchNamespaces = append(searchNamespaces, tenantNS)
			}
			sort.Strings(searchNamespaces)
		}

		var tiers []store.MemoryTier
		if tier != "" {
			tiers = []store.MemoryTier{tier}
		}
		merged := make([]store.MemoryEntry, 0)
		for _, tenantNS := range searchNamespaces {
			hits, err := s.store.SearchMemory(r.Context(), store.MemorySearchFilter{
				TenantNamespace:          tenantNS,
				AutomationName:           automation,
				Query:                    queryText,
				Tiers:                    tiers,
				IncludeQuarantinedBronze: includeBronze,
				Limit:                    limit,
			})
			if err != nil {
				s.logger.Error("search operational memory failed",
					slog.String("namespace", tenantNS),
					slog.Any("error", err),
				)
				s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to search operational memory"})
				return
			}
			merged = append(merged, hits...)
		}
		if len(merged) > limit {
			merged = merged[:limit]
		}
		s.writeJSON(w, http.StatusOK, MemoryListResponse{
			Enabled: s.memoryEnabled,
			Entries: merged,
		})
		return
	}

	listFilter := store.MemoryListFilter{
		AutomationName: automation,
		Tier:           tier,
		Limit:          limit,
	}
	if ns != "" {
		listFilter.TenantNamespace = ns
	} else if restrictNS {
		listFilter.Namespaces = allowedNS
	}

	entries, err := s.store.ListMemoryEntries(r.Context(), listFilter)
	if err != nil {
		s.logger.Error("list operational memory failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list operational memory"})
		return
	}

	filtered := make([]store.MemoryEntry, 0, len(entries))
	for _, e := range entries {
		if restrictNS {
			if _, ok := allowedSet[e.TenantNamespace]; !ok {
				continue
			}
		}
		if !includeBronze && e.Tier == store.MemoryTierBronze && e.ReinforcementCount < store.MinBronzeReinforcements {
			continue
		}
		filtered = append(filtered, e)
	}

	s.writeJSON(w, http.StatusOK, MemoryListResponse{
		Enabled: s.memoryEnabled,
		Entries: filtered,
	})
}

func (s *Server) handlePromoteMemory(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "memory entry id is required"})
		return
	}

	entry, err := s.store.GetMemoryEntry(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory entry not found"})
			return
		}
		s.logger.Error("get memory entry for promote failed", slog.String("id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load memory entry"})
		return
	}

	if len(s.watchNamespaces) > 0 && !s.isWatchedNamespace(entry.TenantNamespace) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("namespace %q is not watched by this controller", entry.TenantNamespace),
		})
		return
	}
	if code, msg := s.auth.authorizeMutation(r.Context(), "update", entry.TenantNamespace, entry.ID); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	svc, err := memory.NewService(memory.ServiceConfig{
		Store:  s.store,
		Audit:  s.audit,
		Logger: s.logger,
		Now:    s.now,
	})
	if err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "memory service unavailable"})
		return
	}

	updated, err := svc.PromoteToGold(r.Context(), entry.ID, s.resolveRequestActor(r.Context()))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory entry not found"})
			return
		}
		s.logger.Error("promote memory entry failed", slog.String("id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to promote memory entry"})
		return
	}
	s.writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "memory entry id is required"})
		return
	}

	entry, err := s.store.GetMemoryEntry(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory entry not found"})
			return
		}
		s.logger.Error("get memory entry for delete failed", slog.String("id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load memory entry"})
		return
	}

	if len(s.watchNamespaces) > 0 && !s.isWatchedNamespace(entry.TenantNamespace) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("namespace %q is not watched by this controller", entry.TenantNamespace),
		})
		return
	}
	if code, msg := s.auth.authorizeMutation(r.Context(), "delete", entry.TenantNamespace, entry.ID); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	svc, err := memory.NewService(memory.ServiceConfig{
		Store:  s.store,
		Audit:  s.audit,
		Logger: s.logger,
		Now:    s.now,
	})
	if err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "memory service unavailable"})
		return
	}

	if err := svc.Forget(r.Context(), entry.ID, s.resolveRequestActor(r.Context())); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory entry not found"})
			return
		}
		s.logger.Error("forget memory entry failed", slog.String("id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to forget memory entry"})
		return
	}

	s.writeJSON(w, http.StatusOK, MemoryDeleteResponse{
		Status: "deleted",
		ID:     entry.ID,
	})
}
