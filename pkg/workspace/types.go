// Package workspace manages user workspace lifecycles on top of Tasch:
// workspace creation, Docker image selection, persistent home directories,
// JupyterLab and VS Code lifecycles, per-user environment configuration, and
// TTL/idle workspace cleanup.
package workspace

import (
	"strings"
	"time"
)

// State represents the lifecycle state of a workspace.
type State string

const (
	StatePending      State = "PENDING"
	StateProvisioning State = "PROVISIONING"
	StateRunning      State = "RUNNING"
	StateStopping     State = "STOPPING"
	StateStopped      State = "STOPPED"
	StateDeleting     State = "DELETING"
	StateFailed       State = "FAILED"
)

// IDEType identifies a browser-accessible IDE service inside a workspace.
type IDEType string

const (
	IDEJupyter IDEType = "jupyter"
	IDEVSCode  IDEType = "vscode"
)

// ImageSpec describes an available workspace Docker image.
type ImageSpec struct {
	Name            string            `json:"name" yaml:"name"`
	DockerImage     string            `json:"docker_image" yaml:"docker_image"`
	Description     string            `json:"description,omitempty" yaml:"description"`
	DefaultGPUs     int               `json:"default_gpus,omitempty" yaml:"default_gpus"`
	DefaultCPUs     int               `json:"default_cpus,omitempty" yaml:"default_cpus"`
	DefaultMemoryMB int64             `json:"default_memory_mb,omitempty" yaml:"default_memory_mb"`
	SupportsJupyter bool              `json:"supports_jupyter" yaml:"supports_jupyter"`
	SupportsVSCode  bool              `json:"supports_vscode" yaml:"supports_vscode"`
	DefaultEnv      map[string]string `json:"default_env,omitempty" yaml:"default_env"`
}

// ServiceEndpoint describes a running IDE service (JupyterLab or VS Code) in a workspace.
type ServiceEndpoint struct {
	Enabled   bool      `json:"enabled"`
	Running   bool      `json:"running"`
	Port      int       `json:"port,omitempty"`
	Host      string    `json:"host,omitempty"`
	URL       string    `json:"url,omitempty"`
	Token     string    `json:"token,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
	Error     string    `json:"error,omitempty"`
}

// hideCredentials removes the token, including the copy in the URL's query.
func (e *ServiceEndpoint) hideCredentials() {
	if e == nil {
		return
	}
	e.Token = ""
	e.URL, _, _ = strings.Cut(e.URL, "?")
}

// Workspace represents a provisioned interactive environment for a user.
type Workspace struct {
	ID                 string            `json:"id"`
	Name               string            `json:"name"`
	Owner              string            `json:"owner"`
	Image              string            `json:"image"`
	DockerImage        string            `json:"docker_image"`
	State              State             `json:"state"`
	NodeName           string            `json:"node_name,omitempty"`
	ContainerID        string            `json:"container_id,omitempty"`
	ContainerName      string            `json:"container_name,omitempty"`
	HomeDir            string            `json:"home_dir"`
	WorkDir            string            `json:"work_dir"`
	Env                map[string]string `json:"env,omitempty"`
	GPUs               int               `json:"gpus,omitempty"`
	CPUs               int               `json:"cpus,omitempty"`
	MemoryMB           int64             `json:"memory_mb,omitempty"`
	TTLSeconds         int               `json:"ttl_seconds,omitempty"`
	IdleTimeoutSeconds int               `json:"idle_timeout_seconds,omitempty"`
	Jupyter            *ServiceEndpoint  `json:"jupyter,omitempty"`
	VSCode             *ServiceEndpoint  `json:"vscode,omitempty"`
	CreatedAt          time.Time         `json:"created_at"`
	UpdatedAt          time.Time         `json:"updated_at"`
	LastActiveAt       time.Time         `json:"last_active_at"`
	ExpiresAt          time.Time         `json:"expires_at,omitempty"`
	Error              string            `json:"error,omitempty"`
}

// IsExpired reports whether the workspace has exceeded its TTL or idle timeout at now.
func (w *Workspace) IsExpired(now time.Time) bool {
	if !w.ExpiresAt.IsZero() && now.After(w.ExpiresAt) {
		return true
	}
	if w.IdleTimeoutSeconds > 0 && !w.LastActiveAt.IsZero() {
		idleDeadline := w.LastActiveAt.Add(time.Duration(w.IdleTimeoutSeconds) * time.Second)
		if now.After(idleDeadline) {
			return true
		}
	}
	return false
}

// CreateRequest specifies parameters for creating a new workspace.
type CreateRequest struct {
	Name               string            `json:"name"`
	Owner              string            `json:"owner"`
	Image              string            `json:"image"`
	GPUs               int               `json:"gpus,omitempty"`
	CPUs               int               `json:"cpus,omitempty"`
	MemoryMB           int64             `json:"memory_mb,omitempty"`
	TTLSeconds         int               `json:"ttl_seconds,omitempty"`
	IdleTimeoutSeconds int               `json:"idle_timeout_seconds,omitempty"`
	EnableJupyter      bool              `json:"enable_jupyter,omitempty"`
	EnableVSCode       bool              `json:"enable_vscode,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
}
