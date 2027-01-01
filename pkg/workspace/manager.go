package workspace

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

// StateStore persists workspace records and per-user environment configuration.
type StateStore interface {
	SaveWorkspace(ws *Workspace) error
	DeleteWorkspace(id string) error
	LoadWorkspaces() ([]*Workspace, error)
	SaveUserEnv(owner string, env map[string]string) error
	LoadUserEnv() (map[string]map[string]string, error)
}

// ManagerConfig configures the workspace lifecycle Manager.
type ManagerConfig struct {
	NodeName                  string
	HostAddress               string
	DefaultTTLSeconds         int
	DefaultIdleTimeoutSeconds int
	JupyterPorts              PortRange
	VSCodePorts               PortRange
	DefaultEnv                map[string]string
	StaticUserEnv             map[string]map[string]string

	// Ceilings on what one request may ask for. 0 is unlimited.
	MaxGPUs     int
	MaxCPUs     int
	MaxMemoryMB int64
}

// Manager coordinates workspace creation, Docker container execution,
// persistent home directories, JupyterLab/VS Code lifecycles, per-user
// environment configuration, and TTL/idle cleanup.
type Manager struct {
	mu         sync.RWMutex
	cfg        ManagerConfig
	catalog    *ImageCatalog
	homes      *HomeManager
	runtime    ContainerRuntime
	store      StateStore
	ports      *PortAllocator
	workspaces map[string]*Workspace
	userEnv    map[string]map[string]string
	now        func() time.Time
}

// NewManager constructs a workspace Manager and loads persisted state if store is non-nil.
func NewManager(
	cfg ManagerConfig,
	catalog *ImageCatalog,
	homes *HomeManager,
	runtime ContainerRuntime,
	store StateStore,
) (*Manager, error) {
	if cfg.HostAddress == "" {
		cfg.HostAddress = "127.0.0.1"
	}
	if cfg.JupyterPorts.Start == 0 {
		cfg.JupyterPorts = PortRange{Start: 8888, End: 8988}
	}
	if cfg.VSCodePorts.Start == 0 {
		cfg.VSCodePorts = PortRange{Start: 8443, End: 8543}
	}

	m := &Manager{
		cfg:        cfg,
		catalog:    catalog,
		homes:      homes,
		runtime:    runtime,
		store:      store,
		workspaces: make(map[string]*Workspace),
		userEnv:    make(map[string]map[string]string),
		now:        time.Now,
	}

	for owner, env := range cfg.StaticUserEnv {
		cp := make(map[string]string, len(env))
		for k, v := range env {
			cp[k] = v
		}
		m.userEnv[owner] = cp
	}

	var claimedPorts []int
	if store != nil {
		loaded, err := store.LoadWorkspaces()
		if err != nil {
			return nil, fmt.Errorf("load workspaces: %w", err)
		}
		for _, ws := range loaded {
			m.workspaces[ws.ID] = ws
			if ws.Jupyter != nil && ws.Jupyter.Port > 0 {
				claimedPorts = append(claimedPorts, ws.Jupyter.Port)
			}
			if ws.VSCode != nil && ws.VSCode.Port > 0 {
				claimedPorts = append(claimedPorts, ws.VSCode.Port)
			}
		}

		loadedEnv, err := store.LoadUserEnv()
		if err != nil {
			return nil, fmt.Errorf("load user env: %w", err)
		}
		for owner, env := range loadedEnv {
			if m.userEnv[owner] == nil {
				m.userEnv[owner] = make(map[string]string)
			}
			for k, v := range env {
				m.userEnv[owner][k] = v
			}
		}
	}

	m.ports = NewPortAllocator(claimedPorts...)
	return m, nil
}

// Images returns the configured Docker image catalog.
func (m *Manager) Images() []ImageSpec {
	return m.catalog.List()
}

const (
	// Limits for an image whose catalog entry names none. Without them the container would have
	// no limit at all.
	fallbackCPUs     = 2
	fallbackMemoryMB = 4096

	minMemoryMB       = 128
	maxTimeoutSeconds = 365 * 24 * 60 * 60
)

// checkLimits refuses sizes that are negative, unusably small, or above the configured ceilings.
// It looks only at what was asked for: the catalog's own defaults are the operator's choice.
func (m *Manager) checkLimits(req CreateRequest) error {
	for _, f := range []struct {
		name            string
		value, min, max int64 // max 0 is unlimited
	}{
		{"gpus", int64(req.GPUs), 1, int64(m.cfg.MaxGPUs)},
		{"cpus", int64(req.CPUs), 1, int64(m.cfg.MaxCPUs)},
		{"memory_mb", req.MemoryMB, minMemoryMB, m.cfg.MaxMemoryMB},
		{"ttl_seconds", int64(req.TTLSeconds), 1, maxTimeoutSeconds},
		{"idle_timeout_seconds", int64(req.IdleTimeoutSeconds), 1, maxTimeoutSeconds},
	} {
		if f.value == 0 { // unset: a default applies
			continue
		}
		if f.value < f.min {
			return fmt.Errorf("%s must be at least %d (got %d)", f.name, f.min, f.value)
		}
		if f.max > 0 && f.value > f.max {
			return fmt.Errorf("%s may be at most %d (got %d)", f.name, f.max, f.value)
		}
	}
	return nil
}

// Create provisions a new workspace, ensures the owner's persistent home directory,
// resolves per-user environment variables, starts the Docker container, and optionally
// launches JupyterLab and/or VS Code.
func (m *Manager) Create(ctx context.Context, req CreateRequest) (*Workspace, error) {
	if err := ValidateOwner(req.Owner); err != nil {
		return nil, err
	}

	if err := m.checkLimits(req); err != nil {
		return nil, err
	}

	spec, err := m.catalog.Resolve(req.Image)
	if err != nil {
		return nil, err
	}
	if req.EnableJupyter && !spec.SupportsJupyter {
		return nil, fmt.Errorf("image %q does not support JupyterLab", spec.Name)
	}
	if req.EnableVSCode && !spec.SupportsVSCode {
		return nil, fmt.Errorf("image %q does not support VS Code", spec.Name)
	}

	homeDir, err := m.homes.EnsureHome(req.Owner)
	if err != nil {
		return nil, err
	}

	id := "ws-" + uuid.New().String()[:8]
	name := req.Name
	if name == "" {
		name = id
	}

	m.mu.RLock()
	for _, existing := range m.workspaces {
		if existing.Owner == req.Owner && existing.Name == name {
			m.mu.RUnlock()
			return nil, fmt.Errorf("workspace %q already exists for user %q", name, req.Owner)
		}
	}
	userDefaults := copyMap(m.userEnv[req.Owner])
	m.mu.RUnlock()

	containerHome := "/home/" + req.Owner
	workDir := "/workspace"
	env, err := ResolveEnv(
		id, name, req.Owner, containerHome, workDir,
		spec.DefaultEnv, m.cfg.DefaultEnv, userDefaults, req.Env,
	)
	if err != nil {
		return nil, err
	}

	gpus := req.GPUs
	if gpus == 0 {
		gpus = spec.DefaultGPUs
	}
	cpus := req.CPUs
	if cpus == 0 {
		cpus = spec.DefaultCPUs
	}
	if cpus == 0 {
		cpus = fallbackCPUs
	}
	memMB := req.MemoryMB
	if memMB == 0 {
		memMB = spec.DefaultMemoryMB
	}
	if memMB == 0 {
		memMB = fallbackMemoryMB
	}
	ttl := req.TTLSeconds
	if ttl == 0 {
		ttl = m.cfg.DefaultTTLSeconds
	}
	idle := req.IdleTimeoutSeconds
	if idle == 0 {
		idle = m.cfg.DefaultIdleTimeoutSeconds
	}

	jupyterPort, err := m.ports.Allocate(m.cfg.JupyterPorts)
	if err != nil {
		return nil, fmt.Errorf("allocate jupyter port: %w", err)
	}
	vscodePort, err := m.ports.Allocate(m.cfg.VSCodePorts)
	if err != nil {
		m.ports.Release(jupyterPort)
		return nil, fmt.Errorf("allocate vscode port: %w", err)
	}

	now := m.now().UTC()
	var expiresAt time.Time
	if ttl > 0 {
		expiresAt = now.Add(time.Duration(ttl) * time.Second)
	}

	ws := &Workspace{
		ID:                 id,
		Name:               name,
		Owner:              req.Owner,
		Image:              spec.Name,
		DockerImage:        spec.DockerImage,
		State:              StateProvisioning,
		NodeName:           m.cfg.NodeName,
		ContainerName:      sanitizeContainerName(id, name),
		HomeDir:            homeDir,
		WorkDir:            workDir,
		Env:                env,
		GPUs:               gpus,
		CPUs:               cpus,
		MemoryMB:           memMB,
		TTLSeconds:         ttl,
		IdleTimeoutSeconds: idle,
		Jupyter: &ServiceEndpoint{
			Enabled: req.EnableJupyter,
			Port:    jupyterPort,
			Host:    m.cfg.HostAddress,
		},
		VSCode: &ServiceEndpoint{
			Enabled: req.EnableVSCode,
			Port:    vscodePort,
			Host:    m.cfg.HostAddress,
		},
		CreatedAt:    now,
		UpdatedAt:    now,
		LastActiveAt: now,
		ExpiresAt:    expiresAt,
	}

	runSpec := RunSpec{
		Name:     ws.ContainerName,
		Image:    ws.DockerImage,
		WorkDir:  workDir,
		Env:      env,
		GPUs:     gpus,
		CPUs:     cpus,
		MemoryMB: memMB,
		Mounts: []MountSpec{
			{HostPath: homeDir, ContainerPath: workDir},
			{HostPath: homeDir, ContainerPath: containerHome},
		},
		Ports: []PortMapping{
			{HostIP: m.cfg.HostAddress, HostPort: jupyterPort, ContainerPort: jupyterPort},
			{HostIP: m.cfg.HostAddress, HostPort: vscodePort, ContainerPort: vscodePort},
		},
		Labels: map[string]string{
			"tasch.workspace.id":    ws.ID,
			"tasch.workspace.name":  ws.Name,
			"tasch.workspace.owner": ws.Owner,
		},
	}

	containerID, err := m.runtime.RunContainer(ctx, runSpec)
	if err != nil {
		m.ports.Release(jupyterPort)
		m.ports.Release(vscodePort)
		return nil, fmt.Errorf("provision workspace container: %w", err)
	}

	ws.ContainerID = containerID
	ws.State = StateRunning
	ws.UpdatedAt = m.now().UTC()

	if req.EnableJupyter {
		if err := startJupyter(ctx, m.runtime, ws); err != nil {
			slog.Warn("workspace created but jupyterlab failed to start", "workspace_id", ws.ID, "error", err)
		}
	}
	if req.EnableVSCode {
		if err := startVSCode(ctx, m.runtime, ws); err != nil {
			slog.Warn("workspace created but vscode failed to start", "workspace_id", ws.ID, "error", err)
		}
	}

	m.mu.Lock()
	m.workspaces[ws.ID] = ws
	m.mu.Unlock()
	m.persistWorkspace(ws)

	return cloneWorkspace(ws), nil
}

// Get looks up a workspace by ID or by name (optionally scoped to owner if non-empty).
func (m *Manager) Get(idOrName, owner string) (*Workspace, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ws, err := m.findLocked(idOrName, owner)
	if err != nil {
		return nil, err
	}
	return cloneWorkspace(ws), nil
}

// List returns workspaces sorted by creation time (newest first).
// If owner is non-empty, only workspaces owned by that user are returned.
//
// Environments and IDE credentials are left out; Get returns them. A listing is what ends up in
// terminals, scripts and screenshots, and an administrator's covers every user.
func (m *Manager) List(owner string) []*Workspace {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Workspace, 0, len(m.workspaces))
	for _, ws := range m.workspaces {
		if owner != "" && ws.Owner != owner {
			continue
		}
		cp := cloneWorkspace(ws)
		cp.Env = nil
		cp.Jupyter.hideCredentials()
		cp.VSCode.hideCredentials()
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// Stop stops IDE services and the workspace container while preserving state and home dir.
func (m *Manager) Stop(ctx context.Context, idOrName, owner string) (*Workspace, error) {
	m.mu.Lock()
	ws, err := m.findLocked(idOrName, owner)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if ws.State == StateStopped {
		cp := cloneWorkspace(ws)
		m.mu.Unlock()
		return cp, nil
	}
	ws.State = StateStopping
	cp := cloneWorkspace(ws)
	m.mu.Unlock()

	_ = stopJupyter(ctx, m.runtime, cp)
	_ = stopVSCode(ctx, m.runtime, cp)
	if cp.ContainerID != "" {
		if err := m.runtime.StopContainer(ctx, cp.ContainerID, 10*time.Second); err != nil {
			return nil, err
		}
	}

	m.mu.Lock()
	ws.State = StateStopped
	ws.Jupyter = cp.Jupyter
	ws.VSCode = cp.VSCode
	ws.UpdatedAt = m.now().UTC()
	out := cloneWorkspace(ws)
	m.mu.Unlock()
	m.persistWorkspace(out)
	return out, nil
}

// Start restarts a stopped workspace container and any previously enabled IDE services.
func (m *Manager) Start(ctx context.Context, idOrName, owner string) (*Workspace, error) {
	m.mu.Lock()
	ws, err := m.findLocked(idOrName, owner)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if ws.State == StateRunning {
		cp := cloneWorkspace(ws)
		m.mu.Unlock()
		return cp, nil
	}
	cp := cloneWorkspace(ws)
	m.mu.Unlock()

	if cp.ContainerID == "" {
		return nil, fmt.Errorf("workspace %s has no container to start", cp.ID)
	}
	if err := m.runtime.StartContainer(ctx, cp.ContainerID); err != nil {
		return nil, err
	}
	cp.State = StateRunning
	cp.LastActiveAt = m.now().UTC()
	cp.UpdatedAt = cp.LastActiveAt

	if cp.Jupyter != nil && cp.Jupyter.Enabled {
		_ = startJupyter(ctx, m.runtime, cp)
	}
	if cp.VSCode != nil && cp.VSCode.Enabled {
		_ = startVSCode(ctx, m.runtime, cp)
	}

	m.mu.Lock()
	ws.State = StateRunning
	ws.Jupyter = cp.Jupyter
	ws.VSCode = cp.VSCode
	ws.LastActiveAt = cp.LastActiveAt
	ws.UpdatedAt = cp.UpdatedAt
	out := cloneWorkspace(ws)
	m.mu.Unlock()
	m.persistWorkspace(out)
	return out, nil
}

// Delete removes the workspace container and metadata, releasing its ports.
// The user's persistent home directory is preserved unless purgeHome is true.
func (m *Manager) Delete(ctx context.Context, idOrName, owner string, purgeHome bool) error {
	m.mu.Lock()
	ws, err := m.findLocked(idOrName, owner)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	ws.State = StateDeleting
	cp := cloneWorkspace(ws)
	m.mu.Unlock()

	_ = stopJupyter(ctx, m.runtime, cp)
	_ = stopVSCode(ctx, m.runtime, cp)
	if cp.ContainerID != "" {
		if err := m.runtime.RemoveContainer(ctx, cp.ContainerID, true); err != nil {
			return err
		}
	}

	if cp.Jupyter != nil {
		m.ports.Release(cp.Jupyter.Port)
	}
	if cp.VSCode != nil {
		m.ports.Release(cp.VSCode.Port)
	}

	m.mu.Lock()
	delete(m.workspaces, cp.ID)
	m.mu.Unlock()

	if m.store != nil {
		if err := m.store.DeleteWorkspace(cp.ID); err != nil {
			slog.Warn("failed to delete workspace from store", "workspace_id", cp.ID, "error", err)
		}
	}

	if purgeHome {
		if err := m.homes.PurgeHome(cp.Owner); err != nil {
			return err
		}
	}
	return nil
}

// StartIDE starts JupyterLab or VS Code inside a running workspace.
func (m *Manager) StartIDE(ctx context.Context, idOrName, owner string, ide IDEType) (*ServiceEndpoint, error) {
	m.mu.Lock()
	ws, err := m.findLocked(idOrName, owner)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	spec, specErr := m.catalog.Resolve(ws.Image)
	cp := cloneWorkspace(ws)
	m.mu.Unlock()

	if specErr == nil {
		if ide == IDEJupyter && !spec.SupportsJupyter {
			return nil, fmt.Errorf("image %q does not support JupyterLab", spec.Name)
		}
		if ide == IDEVSCode && !spec.SupportsVSCode {
			return nil, fmt.Errorf("image %q does not support VS Code", spec.Name)
		}
	}

	switch ide {
	case IDEJupyter:
		if err := startJupyter(ctx, m.runtime, cp); err != nil {
			return nil, err
		}
	case IDEVSCode:
		if err := startVSCode(ctx, m.runtime, cp); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown IDE type %q", ide)
	}

	now := m.now().UTC()
	m.mu.Lock()
	ws.Jupyter = cp.Jupyter
	ws.VSCode = cp.VSCode
	ws.LastActiveAt = now
	ws.UpdatedAt = now
	out := cloneWorkspace(ws)
	m.mu.Unlock()
	m.persistWorkspace(out)

	if ide == IDEJupyter {
		return out.Jupyter, nil
	}
	return out.VSCode, nil
}

// StopIDE stops JupyterLab or VS Code inside a running workspace.
func (m *Manager) StopIDE(ctx context.Context, idOrName, owner string, ide IDEType) (*ServiceEndpoint, error) {
	m.mu.Lock()
	ws, err := m.findLocked(idOrName, owner)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	cp := cloneWorkspace(ws)
	m.mu.Unlock()

	switch ide {
	case IDEJupyter:
		if err := stopJupyter(ctx, m.runtime, cp); err != nil {
			return nil, err
		}
		if cp.Jupyter != nil {
			cp.Jupyter.Enabled = false
		}
	case IDEVSCode:
		if err := stopVSCode(ctx, m.runtime, cp); err != nil {
			return nil, err
		}
		if cp.VSCode != nil {
			cp.VSCode.Enabled = false
		}
	default:
		return nil, fmt.Errorf("unknown IDE type %q", ide)
	}

	now := m.now().UTC()
	m.mu.Lock()
	ws.Jupyter = cp.Jupyter
	ws.VSCode = cp.VSCode
	ws.UpdatedAt = now
	out := cloneWorkspace(ws)
	m.mu.Unlock()
	m.persistWorkspace(out)

	if ide == IDEJupyter {
		return out.Jupyter, nil
	}
	return out.VSCode, nil
}

// CheckIDE probes the live process status of JupyterLab or VS Code inside the workspace.
func (m *Manager) CheckIDE(ctx context.Context, idOrName, owner string, ide IDEType) (*ServiceEndpoint, error) {
	m.mu.RLock()
	ws, err := m.findLocked(idOrName, owner)
	if err != nil {
		m.mu.RUnlock()
		return nil, err
	}
	cp := cloneWorkspace(ws)
	m.mu.RUnlock()

	switch ide {
	case IDEJupyter:
		checkJupyter(ctx, m.runtime, cp)
		return cp.Jupyter, nil
	case IDEVSCode:
		checkVSCode(ctx, m.runtime, cp)
		return cp.VSCode, nil
	default:
		return nil, fmt.Errorf("unknown IDE type %q", ide)
	}
}

// Touch updates LastActiveAt for a workspace to reset its idle timeout.
func (m *Manager) Touch(idOrName, owner string) (*Workspace, error) {
	m.mu.Lock()
	ws, err := m.findLocked(idOrName, owner)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	now := m.now().UTC()
	ws.LastActiveAt = now
	ws.UpdatedAt = now
	out := cloneWorkspace(ws)
	m.mu.Unlock()
	m.persistWorkspace(out)
	return out, nil
}

// CleanupExpired deletes workspaces that have exceeded their TTL or idle timeout.
// Persistent home directories are always preserved during automatic cleanup.
func (m *Manager) CleanupExpired(ctx context.Context) (int, error) {
	now := m.now().UTC()
	m.mu.RLock()
	var expiredIDs []string
	for _, ws := range m.workspaces {
		if ws.IsExpired(now) {
			expiredIDs = append(expiredIDs, ws.ID)
		}
	}
	m.mu.RUnlock()

	cleaned := 0
	var firstErr error
	for _, id := range expiredIDs {
		if err := m.Delete(ctx, id, "", false); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			slog.Warn("failed to clean up expired workspace", "workspace_id", id, "error", err)
			continue
		}
		cleaned++
		slog.Info("cleaned up expired workspace", "workspace_id", id)
	}
	return cleaned, firstErr
}

// RunReaper periodically runs CleanupExpired until ctx is cancelled.
func (m *Manager) RunReaper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = m.CleanupExpired(ctx)
		}
	}
}

// GetUserEnv returns a copy of the configured per-user environment variables.
func (m *Manager) GetUserEnv(owner string) (map[string]string, error) {
	if err := ValidateOwner(owner); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return copyMap(m.userEnv[owner]), nil
}

// SetUserEnv merges updates into owner's per-user environment configuration and persists it.
func (m *Manager) SetUserEnv(owner string, updates map[string]string) (map[string]string, error) {
	if err := ValidateOwner(owner); err != nil {
		return nil, err
	}
	if err := ValidateEnvMap(updates); err != nil {
		return nil, err
	}

	m.mu.Lock()
	if m.userEnv[owner] == nil {
		m.userEnv[owner] = make(map[string]string)
	}
	for k, v := range updates {
		m.userEnv[owner][k] = v
	}
	cp := copyMap(m.userEnv[owner])
	m.mu.Unlock()

	if m.store != nil {
		if err := m.store.SaveUserEnv(owner, cp); err != nil {
			return nil, fmt.Errorf("persist user env: %w", err)
		}
	}
	return cp, nil
}

// UnsetUserEnv removes keys from owner's per-user environment configuration.
func (m *Manager) UnsetUserEnv(owner string, keys []string) (map[string]string, error) {
	if err := ValidateOwner(owner); err != nil {
		return nil, err
	}
	m.mu.Lock()
	env := m.userEnv[owner]
	for _, k := range keys {
		delete(env, k)
	}
	cp := copyMap(env)
	m.mu.Unlock()

	if m.store != nil {
		if err := m.store.SaveUserEnv(owner, cp); err != nil {
			return nil, fmt.Errorf("persist user env: %w", err)
		}
	}
	return cp, nil
}

func (m *Manager) findLocked(idOrName, owner string) (*Workspace, error) {
	if ws, ok := m.workspaces[idOrName]; ok {
		if owner != "" && ws.Owner != owner {
			return nil, fmt.Errorf("workspace %q not found", idOrName)
		}
		return ws, nil
	}
	for _, ws := range m.workspaces {
		if ws.Name == idOrName && (owner == "" || ws.Owner == owner) {
			return ws, nil
		}
	}
	return nil, fmt.Errorf("workspace %q not found", idOrName)
}

func (m *Manager) persistWorkspace(ws *Workspace) {
	if m.store == nil {
		return
	}
	if err := m.store.SaveWorkspace(ws); err != nil {
		slog.Warn("failed to persist workspace", "workspace_id", ws.ID, "error", err)
	}
}

func copyMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneWorkspace(ws *Workspace) *Workspace {
	if ws == nil {
		return nil
	}
	cp := *ws
	cp.Env = copyMap(ws.Env)
	if ws.Jupyter != nil {
		j := *ws.Jupyter
		cp.Jupyter = &j
	}
	if ws.VSCode != nil {
		v := *ws.VSCode
		cp.VSCode = &v
	}
	return &cp
}
