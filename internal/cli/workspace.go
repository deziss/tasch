package cli

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/pkg/workspace"
	"github.com/spf13/cobra"
)

// WorkspaceCmd manages interactive container workspaces, Docker image selection,
// persistent home directories, JupyterLab/VS Code lifecycles, per-user env, and cleanup.
func WorkspaceCmd(cfgLoader func() *config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "workspace",
		Aliases: []string{"ws"},
		Short:   "Manage interactive workspaces (Docker, JupyterLab, VS Code)",
	}
	cmd.AddCommand(
		wsCreateCmd(cfgLoader),
		wsListCmd(cfgLoader),
		wsStatusCmd(cfgLoader),
		wsStopCmd(cfgLoader),
		wsStartCmd(cfgLoader),
		wsDeleteCmd(cfgLoader),
		wsImagesCmd(cfgLoader),
		wsIDECmd(cfgLoader, workspace.IDEJupyter, "jupyter", "Manage JupyterLab inside a workspace"),
		wsIDECmd(cfgLoader, workspace.IDEVSCode, "vscode", "Manage VS Code (code-server) inside a workspace"),
		wsEnvCmd(cfgLoader),
		wsCleanupCmd(cfgLoader),
	)
	return cmd
}

type wsClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func newWSClient(cfg *config.Config) *wsClient {
	scheme := "http"
	tlsCfg := &tls.Config{}
	if cfg.API.TLS && cfg.TLS.Enabled {
		scheme = "https"
		if cfg.TLS.CAFile != "" {
			caPEM, err := os.ReadFile(cfg.TLS.CAFile)
			if err != nil {
				log.Fatalf("Failed to read TLS CA %s: %v", cfg.TLS.CAFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				log.Fatalf("TLS CA %s contains no usable certificates", cfg.TLS.CAFile)
			}
			tlsCfg.RootCAs = pool
		}
	}

	bind := cfg.API.Bind
	if bind == "" {
		bind = "127.0.0.1:8080"
	}
	host, port, err := net.SplitHostPort(bind)
	if err != nil {
		host = cfg.MasterAddr
		port = "8080"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		if cfg.MasterAddr != "" {
			host = cfg.MasterAddr
		} else {
			host = "127.0.0.1"
		}
	}

	tr := &http.Transport{TLSClientConfig: tlsCfg}
	return &wsClient{
		baseURL: fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(host, port)),
		token:   cfg.ClientToken,
		http:    &http.Client{Timeout: 60 * time.Second, Transport: tr},
	}
}

func (c *wsClient) do(method, path string, body any, out any) {
	var rdr io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			log.Fatalf("encode request: %v", err)
		}
		rdr = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.baseURL+path, rdr)
	if err != nil {
		log.Fatalf("build request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		log.Fatalf("Workspace API request failed (%s %s): %v", method, c.baseURL+path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errBody) == nil && errBody.Error != "" {
			log.Fatalf("Workspace API error (%d): %s", resp.StatusCode, errBody.Error)
		}
		log.Fatalf("Workspace API error (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			log.Fatalf("decode response: %v", err)
		}
	}
}

func wsCreateCmd(cfgLoader func() *config.Config) *cobra.Command {
	var name, image, owner string
	var gpus, cpus, ttl, idle int
	var memMB int64
	var jupyter, vscode bool
	var envs []string

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create and start a new workspace",
		Run: func(cmd *cobra.Command, args []string) {
			envMap, err := parseEnvSlice(envs)
			if err != nil {
				log.Fatal(err)
			}
			req := workspace.CreateRequest{
				Name:               name,
				Owner:              owner,
				Image:              image,
				GPUs:               gpus,
				CPUs:               cpus,
				MemoryMB:           memMB,
				TTLSeconds:         ttl,
				IdleTimeoutSeconds: idle,
				EnableJupyter:      jupyter,
				EnableVSCode:       vscode,
				Env:                envMap,
			}
			var ws workspace.Workspace
			newWSClient(cfgLoader()).do(http.MethodPost, "/api/v1/workspaces", req, &ws)
			printWorkspaceDetail(&ws)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Workspace name (defaults to generated ID)")
	cmd.Flags().StringVar(&image, "image", "", "Docker image alias or reference")
	cmd.Flags().StringVar(&owner, "user", "", "Owner username (admin only)")
	cmd.Flags().IntVar(&gpus, "gpus", 0, "GPUs to allocate")
	cmd.Flags().IntVar(&cpus, "cpus", 0, "CPUs to allocate")
	cmd.Flags().Int64Var(&memMB, "memory", 0, "Memory in MB")
	cmd.Flags().IntVar(&ttl, "ttl", 0, "Max lifetime in seconds (0 = config default)")
	cmd.Flags().IntVar(&idle, "idle-timeout", 0, "Idle timeout in seconds (0 = config default)")
	cmd.Flags().BoolVar(&jupyter, "jupyter", false, "Start JupyterLab on creation")
	cmd.Flags().BoolVar(&vscode, "vscode", false, "Start VS Code (code-server) on creation")
	cmd.Flags().StringArrayVarP(&envs, "env", "e", nil, "KEY=VALUE environment variable")
	return cmd
}

func wsListCmd(cfgLoader func() *config.Config) *cobra.Command {
	var user string
	var all bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List workspaces",
		Run: func(cmd *cobra.Command, args []string) {
			q := url.Values{}
			if all {
				q.Set("all", "true")
			}
			if user != "" {
				q.Set("user", user)
			}
			path := "/api/v1/workspaces"
			if enc := q.Encode(); enc != "" {
				path += "?" + enc
			}
			var resp struct {
				Workspaces []*workspace.Workspace `json:"workspaces"`
			}
			newWSClient(cfgLoader()).do(http.MethodGet, path, nil, &resp)
			if len(resp.Workspaces) == 0 {
				fmt.Println("No workspaces.")
				return
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "ID\tNAME\tOWNER\tIMAGE\tSTATE\tJUPYTER\tVSCODE\tEXPIRES")
			for _, ws := range resp.Workspaces {
				jup := "-"
				if ws.Jupyter != nil && ws.Jupyter.Running {
					jup = fmt.Sprintf(":%d", ws.Jupyter.Port)
				}
				vsc := "-"
				if ws.VSCode != nil && ws.VSCode.Running {
					vsc = fmt.Sprintf(":%d", ws.VSCode.Port)
				}
				exp := "-"
				if !ws.ExpiresAt.IsZero() {
					exp = ws.ExpiresAt.Format(time.RFC3339)
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					ws.ID, ws.Name, ws.Owner, ws.Image, ws.State, jup, vsc, exp)
			}
			_ = w.Flush()
		},
	}
	cmd.Flags().StringVar(&user, "user", "", "Filter by owner")
	cmd.Flags().BoolVar(&all, "all", false, "Show all users' workspaces (admin)")
	return cmd
}

func wsStatusCmd(cfgLoader func() *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "status <id|name>",
		Short: "Show workspace details and IDE endpoints",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			var ws workspace.Workspace
			newWSClient(cfgLoader()).do(http.MethodGet, "/api/v1/workspaces/"+url.PathEscape(args[0]), nil, &ws)
			printWorkspaceDetail(&ws)
		},
	}
}

func wsStopCmd(cfgLoader func() *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "stop <id|name>",
		Short: "Stop a running workspace (preserves container and home directory)",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			var ws workspace.Workspace
			newWSClient(cfgLoader()).do(http.MethodPost, "/api/v1/workspaces/"+url.PathEscape(args[0])+"/stop", nil, &ws)
			fmt.Printf("Workspace %s (%s) stopped.\n", ws.ID, ws.Name)
		},
	}
}

func wsStartCmd(cfgLoader func() *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "start <id|name>",
		Short: "Start a stopped workspace",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			var ws workspace.Workspace
			newWSClient(cfgLoader()).do(http.MethodPost, "/api/v1/workspaces/"+url.PathEscape(args[0])+"/start", nil, &ws)
			printWorkspaceDetail(&ws)
		},
	}
}

func wsDeleteCmd(cfgLoader func() *config.Config) *cobra.Command {
	var purgeHome bool
	cmd := &cobra.Command{
		Use:   "delete <id|name>",
		Short: "Delete a workspace container (keeps persistent home unless --purge-home)",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			path := "/api/v1/workspaces/" + url.PathEscape(args[0])
			if purgeHome {
				path += "?purge_home=true"
			}
			newWSClient(cfgLoader()).do(http.MethodDelete, path, nil, nil)
			fmt.Printf("Workspace %s deleted (purge_home=%v).\n", args[0], purgeHome)
		},
	}
	cmd.Flags().BoolVar(&purgeHome, "purge-home", false, "Also delete the user's persistent home directory")
	return cmd
}

func wsImagesCmd(cfgLoader func() *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "images",
		Short: "List available workspace Docker images",
		Run: func(cmd *cobra.Command, args []string) {
			var resp struct {
				Images []workspace.ImageSpec `json:"images"`
			}
			newWSClient(cfgLoader()).do(http.MethodGet, "/api/v1/workspace-images", nil, &resp)
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "NAME\tDOCKER IMAGE\tJUPYTER\tVSCODE\tDESCRIPTION")
			for _, img := range resp.Images {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%v\t%v\t%s\n",
					img.Name, img.DockerImage, img.SupportsJupyter, img.SupportsVSCode, img.Description)
			}
			_ = w.Flush()
		},
	}
}

func wsIDECmd(cfgLoader func() *config.Config, ide workspace.IDEType, use, short string) *cobra.Command {
	cmd := &cobra.Command{Use: use, Short: short}
	for _, action := range []string{"start", "stop", "status"} {
		act := action
		method := http.MethodPost
		if act == "status" {
			method = http.MethodGet
		}
		cmd.AddCommand(&cobra.Command{
			Use:   act + " <id|name>",
			Short: fmt.Sprintf("%s %s in a workspace", strings.ToUpper(act[:1])+act[1:], use),
			Args:  cobra.ExactArgs(1),
			Run: func(cmd *cobra.Command, args []string) {
				var ep workspace.ServiceEndpoint
				path := fmt.Sprintf("/api/v1/workspaces/%s/%s/%s", url.PathEscape(args[0]), ide, act)
				newWSClient(cfgLoader()).do(method, path, nil, &ep)
				fmt.Printf("%s: running=%v port=%d url=%s\n", ide, ep.Running, ep.Port, ep.URL)
				if ep.Token != "" && ep.Running {
					fmt.Printf("  token/password: %s\n", ep.Token)
				}
			},
		})
	}
	return cmd
}

func wsEnvCmd(cfgLoader func() *config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "env",
		Short: "Manage per-user workspace environment configuration",
	}

	var user string
	getCmd := &cobra.Command{
		Use:   "get",
		Short: "Show per-user environment variables",
		Run: func(cmd *cobra.Command, args []string) {
			u := resolveEnvUser(user)
			var resp struct {
				User string            `json:"user"`
				Env  map[string]string `json:"env"`
			}
			newWSClient(cfgLoader()).do(http.MethodGet, "/api/v1/workspace-env/"+url.PathEscape(u), nil, &resp)
			if len(resp.Env) == 0 {
				fmt.Printf("No per-user environment variables set for %s.\n", resp.User)
				return
			}
			for k, v := range resp.Env {
				fmt.Printf("%s=%s\n", k, v)
			}
		},
	}
	getCmd.Flags().StringVar(&user, "user", "", "Target username (defaults to current user)")

	var setUser string
	setCmd := &cobra.Command{
		Use:   "set KEY=VALUE [KEY=VALUE...]",
		Short: "Set per-user environment variables",
		Args:  cobra.MinimumNArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			u := resolveEnvUser(setUser)
			envMap, err := parseEnvSlice(args)
			if err != nil {
				log.Fatal(err)
			}
			var resp struct {
				User string            `json:"user"`
				Env  map[string]string `json:"env"`
			}
			newWSClient(cfgLoader()).do(http.MethodPut, "/api/v1/workspace-env/"+url.PathEscape(u),
				map[string]any{"env": envMap}, &resp)
			fmt.Printf("Updated environment for %s (%d variable(s)).\n", resp.User, len(resp.Env))
		},
	}
	setCmd.Flags().StringVar(&setUser, "user", "", "Target username (defaults to current user)")

	var unsetUser string
	unsetCmd := &cobra.Command{
		Use:   "unset KEY [KEY...]",
		Short: "Remove per-user environment variables",
		Args:  cobra.MinimumNArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			u := resolveEnvUser(unsetUser)
			var resp struct {
				User string            `json:"user"`
				Env  map[string]string `json:"env"`
			}
			newWSClient(cfgLoader()).do(http.MethodPost, "/api/v1/workspace-env/"+url.PathEscape(u)+"/unset",
				map[string]any{"keys": args}, &resp)
			fmt.Printf("Updated environment for %s (%d variable(s) remaining).\n", resp.User, len(resp.Env))
		},
	}
	unsetCmd.Flags().StringVar(&unsetUser, "user", "", "Target username (defaults to current user)")

	cmd.AddCommand(getCmd, setCmd, unsetCmd)
	return cmd
}

func wsCleanupCmd(cfgLoader func() *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "cleanup",
		Short: "Clean up expired or idle workspaces (preserves persistent home directories)",
		Run: func(cmd *cobra.Command, args []string) {
			var resp struct {
				Cleaned int `json:"cleaned"`
			}
			newWSClient(cfgLoader()).do(http.MethodPost, "/api/v1/workspaces/cleanup", nil, &resp)
			fmt.Printf("Cleaned up %d expired workspace(s).\n", resp.Cleaned)
		},
	}
}

func printWorkspaceDetail(ws *workspace.Workspace) {
	fmt.Printf("Workspace %s (%s)\n", ws.ID, ws.Name)
	fmt.Printf("  Owner:      %s\n", ws.Owner)
	fmt.Printf("  State:      %s\n", ws.State)
	fmt.Printf("  Image:      %s (%s)\n", ws.Image, ws.DockerImage)
	fmt.Printf("  Home Dir:   %s -> %s\n", ws.HomeDir, ws.WorkDir)
	if ws.ContainerID != "" {
		fmt.Printf("  Container:  %s (%s)\n", ws.ContainerName, ws.ContainerID)
	}
	if ws.Jupyter != nil && (ws.Jupyter.Running || ws.Jupyter.Enabled) {
		fmt.Printf("  JupyterLab: running=%v url=%s\n", ws.Jupyter.Running, ws.Jupyter.URL)
	}
	if ws.VSCode != nil && (ws.VSCode.Running || ws.VSCode.Enabled) {
		fmt.Printf("  VS Code:    running=%v url=%s password=%s\n", ws.VSCode.Running, ws.VSCode.URL, ws.VSCode.Token)
	}
	if !ws.ExpiresAt.IsZero() {
		fmt.Printf("  Expires At: %s\n", ws.ExpiresAt.Format(time.RFC3339))
	}
}

func parseEnvSlice(items []string) (map[string]string, error) {
	out := make(map[string]string, len(items))
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid env %q: expected KEY=VALUE", item)
		}
		out[k] = v
	}
	return out, nil
}

func resolveEnvUser(flagVal string) string {
	if flagVal != "" {
		return flagVal
	}
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	if u := os.Getenv("USERNAME"); u != "" {
		return u
	}
	return "anonymous"
}
