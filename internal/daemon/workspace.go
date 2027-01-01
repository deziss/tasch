package daemon

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/pkg/workspace"
)

// newWorkspaceManager builds the workspace.Manager from Tasch config and BoltDB store.
func newWorkspaceManager(cfg *config.Config, store workspace.StateStore) (*workspace.Manager, error) {
	homeBase := cfg.Workspace.HomeBaseDir
	if homeBase == "" {
		homeBase = filepath.Join(filepath.Dir(config.StorePath()), "workspaces", "homes")
	}
	homes, err := workspace.NewHomeManager(homeBase)
	if err != nil {
		return nil, err
	}

	images := make([]workspace.ImageSpec, 0, len(cfg.Workspace.Images))
	for _, img := range cfg.Workspace.Images {
		images = append(images, workspace.ImageSpec{
			Name:            img.Name,
			DockerImage:     img.DockerImage,
			Description:     img.Description,
			DefaultGPUs:     img.DefaultGPUs,
			DefaultCPUs:     img.DefaultCPUs,
			DefaultMemoryMB: img.DefaultMemoryMB,
			SupportsJupyter: img.SupportsJupyter,
			SupportsVSCode:  img.SupportsVSCode,
			DefaultEnv:      img.DefaultEnv,
		})
	}
	catalog := workspace.NewImageCatalog(images, cfg.Workspace.DefaultImage, cfg.Workspace.AllowCustomImages)
	runtime := workspace.NewDockerCLI(cfg.Workspace.DockerBinary)

	mgrCfg := workspace.ManagerConfig{
		NodeName:                  cfg.NodeName,
		HostAddress:               cfg.Workspace.HostAddress,
		DefaultTTLSeconds:         cfg.Workspace.DefaultTTLSeconds,
		DefaultIdleTimeoutSeconds: cfg.Workspace.DefaultIdleTimeoutSeconds,
		JupyterPorts: workspace.PortRange{
			Start: cfg.Workspace.JupyterPortStart,
			End:   cfg.Workspace.JupyterPortEnd,
		},
		VSCodePorts: workspace.PortRange{
			Start: cfg.Workspace.VSCodePortStart,
			End:   cfg.Workspace.VSCodePortEnd,
		},
		DefaultEnv:    cfg.Workspace.DefaultEnv,
		StaticUserEnv: cfg.Workspace.UserEnv,
		MaxGPUs:       cfg.Workspace.MaxGPUs,
		MaxCPUs:       cfg.Workspace.MaxCPUs,
		MaxMemoryMB:   cfg.Workspace.MaxMemoryMB,
	}
	return workspace.NewManager(mgrCfg, catalog, homes, runtime, store)
}

// registerWorkspaceRoutes mounts the workspace lifecycle HTTP/JSON API onto mux.
func registerWorkspaceRoutes(mux *http.ServeMux, mgr *workspace.Manager, authn *auth.Authenticator, trustedOrigins []string) {
	if mgr == nil {
		return
	}

	// A browser sends these requests from any page the user has open, and with authentication off
	// nothing else would tell them apart from the user's own. Origins already trusted with the
	// scheduler API are trusted here.
	crossOrigin := http.NewCrossOriginProtection()
	for _, origin := range trustedOrigins {
		if err := crossOrigin.AddTrustedOrigin(strings.TrimSuffix(origin, "/")); err != nil {
			slog.Warn("ignoring an invalid entry in api.cors_origins for workspaces", "origin", origin, "error", err)
		}
	}

	withAuth := func(fn func(w http.ResponseWriter, r *http.Request, p *auth.Principal)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if err := crossOrigin.Check(r); err != nil {
				writeJSONError(w, http.StatusForbidden, err.Error())
				return
			}
			p, err := authn.AuthenticateHeader(r.Header.Get("Authorization"))
			if err != nil {
				writeJSONError(w, http.StatusUnauthorized, err.Error())
				return
			}
			if p.Role == auth.RoleWorker {
				writeJSONError(w, http.StatusForbidden, "workers cannot manage workspaces")
				return
			}
			fn(w, r, p)
		}
	}

	mux.HandleFunc("/api/v1/workspace-images", withAuth(func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"images": mgr.Images()})
	}))

	mux.HandleFunc("/api/v1/workspaces/cleanup", withAuth(func(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if p.Role != auth.RoleAdmin {
			writeJSONError(w, http.StatusForbidden, "workspace cleanup requires an admin principal")
			return
		}
		cleaned, err := mgr.CleanupExpired(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"cleaned": cleaned})
	}))

	mux.HandleFunc("/api/v1/workspaces", withAuth(func(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
		switch r.Method {
		case http.MethodGet:
			owner := p.Name
			if p.Role == auth.RoleAdmin {
				if r.URL.Query().Get("all") == "true" {
					owner = ""
				} else if q := r.URL.Query().Get("user"); q != "" {
					owner = q
				} else {
					owner = ""
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"workspaces": mgr.List(owner)})

		case http.MethodPost:
			var req workspace.CreateRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
				return
			}
			if p.Role != auth.RoleAdmin || req.Owner == "" {
				req.Owner = p.Name
			}
			ws, err := mgr.Create(r.Context(), req)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusCreated, ws)

		default:
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	}))

	mux.HandleFunc("/api/v1/workspaces/", withAuth(func(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/workspaces/")
		parts := strings.Split(strings.Trim(rest, "/"), "/")
		if len(parts) == 0 || parts[0] == "" {
			writeJSONError(w, http.StatusNotFound, "workspace id required")
			return
		}
		id := parts[0]
		scopeOwner := ""
		if p.Role != auth.RoleAdmin {
			scopeOwner = p.Name
		}

		if len(parts) == 1 {
			switch r.Method {
			case http.MethodGet:
				ws, err := mgr.Get(id, scopeOwner)
				if err != nil {
					writeJSONError(w, http.StatusNotFound, err.Error())
					return
				}
				writeJSON(w, http.StatusOK, ws)
			case http.MethodDelete:
				purge := r.URL.Query().Get("purge_home") == "true"
				if err := mgr.Delete(r.Context(), id, scopeOwner, purge); err != nil {
					writeJSONError(w, http.StatusNotFound, err.Error())
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"deleted": id, "purge_home": purge})
			default:
				writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			}
			return
		}

		if len(parts) == 2 {
			if r.Method != http.MethodPost {
				writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
				return
			}
			var ws *workspace.Workspace
			var err error
			switch parts[1] {
			case "stop":
				ws, err = mgr.Stop(r.Context(), id, scopeOwner)
			case "start":
				ws, err = mgr.Start(r.Context(), id, scopeOwner)
			case "touch":
				ws, err = mgr.Touch(id, scopeOwner)
			default:
				writeJSONError(w, http.StatusNotFound, "unknown workspace action")
				return
			}
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, ws)
			return
		}

		if len(parts) == 3 && (parts[1] == string(workspace.IDEJupyter) || parts[1] == string(workspace.IDEVSCode)) {
			ide := workspace.IDEType(parts[1])
			var ep *workspace.ServiceEndpoint
			var err error
			switch parts[2] {
			case "start":
				if r.Method != http.MethodPost {
					writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
					return
				}
				ep, err = mgr.StartIDE(r.Context(), id, scopeOwner, ide)
			case "stop":
				if r.Method != http.MethodPost {
					writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
					return
				}
				ep, err = mgr.StopIDE(r.Context(), id, scopeOwner, ide)
			case "status":
				if r.Method != http.MethodGet {
					writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
					return
				}
				ep, err = mgr.CheckIDE(r.Context(), id, scopeOwner, ide)
			default:
				writeJSONError(w, http.StatusNotFound, "unknown IDE action")
				return
			}
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, ep)
			return
		}

		writeJSONError(w, http.StatusNotFound, "unknown workspace endpoint")
	}))

	mux.HandleFunc("/api/v1/workspace-env/", withAuth(func(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/workspace-env/")
		parts := strings.Split(strings.Trim(rest, "/"), "/")
		if len(parts) == 0 || parts[0] == "" {
			writeJSONError(w, http.StatusBadRequest, "user required")
			return
		}
		targetUser := parts[0]
		if p.Role != auth.RoleAdmin && targetUser != p.Name {
			writeJSONError(w, http.StatusForbidden, "cannot access another user's environment configuration")
			return
		}

		if len(parts) == 1 {
			switch r.Method {
			case http.MethodGet:
				env, err := mgr.GetUserEnv(targetUser)
				if err != nil {
					writeJSONError(w, http.StatusBadRequest, err.Error())
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"user": targetUser, "env": env})
			case http.MethodPut:
				var body struct {
					Env map[string]string `json:"env"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
					return
				}
				env, err := mgr.SetUserEnv(targetUser, body.Env)
				if err != nil {
					writeJSONError(w, http.StatusBadRequest, err.Error())
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"user": targetUser, "env": env})
			default:
				writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			}
			return
		}

		if len(parts) == 2 && parts[1] == "unset" && r.Method == http.MethodPost {
			var body struct {
				Keys []string `json:"keys"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
				return
			}
			env, err := mgr.UnsetUserEnv(targetUser, body.Keys)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"user": targetUser, "env": env})
			return
		}

		writeJSONError(w, http.StatusNotFound, "unknown workspace-env endpoint")
	}))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
