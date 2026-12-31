package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

func checkWSOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	normalized := strings.TrimRight(strings.ToLower(origin), "/")
	allowed := strings.TrimSpace(os.Getenv("ALLOWED_ORIGINS"))
	if allowed == "" {
		allowed = strings.TrimSpace(os.Getenv("CORS_ORIGINS"))
	}
	for _, raw := range strings.Split(allowed, ",") {
		entry := strings.TrimRight(strings.ToLower(strings.TrimSpace(raw)), "/")
		if entry == "" {
			continue
		}
		if entry == "*" || entry == normalized {
			return true
		}
	}
	return false
}

var upgrader = websocket.Upgrader{
	CheckOrigin:     checkWSOrigin,
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
}

// wsWriter serializes writes on a single websocket connection. gorilla
// forbids concurrent writers; the pod-log stream has a heartbeat goroutine
// writing alongside the scanner loop, and exec multiplexes stdout/stderr.
type wsWriter struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func newWSWriter(c *websocket.Conn) *wsWriter { return &wsWriter{conn: c} }

func (w *wsWriter) writeJSON(v any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.conn.WriteJSON(v)
}

func (w *wsWriter) writeMessage(messageType int, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.conn.WriteMessage(messageType, data)
}

// RegisterWSRoutes registers the WebSocket-based routes (logs, exec)
// and the write-action REST routes on the supplied mux.
func (h *WorkloadHandler) RegisterWSRoutes(mux *http.ServeMux, restCfg *rest.Config, cfg wsConfig) {
	mux.HandleFunc("GET /api/v1/k8s/pods/{namespace}/{name}/logs", h.handlePodLogsWS)

	if cfg.ExecEnabled {
		h.restConfig = restCfg
		h.execAllowedCmds = cfg.ExecAllowedCommands
		mux.HandleFunc("GET /api/v1/k8s/pods/{namespace}/{name}/exec", h.handlePodExec)
	}

	if cfg.WriteEnabled {
		h.protectedNS = cfg.ProtectedNamespaces
		mux.HandleFunc("POST /api/v1/k8s/actions/scale", h.handleScale)
		mux.HandleFunc("POST /api/v1/k8s/actions/restart", h.handleRestart)
		mux.HandleFunc("POST /api/v1/k8s/actions/delete", h.handleDelete)
	}

	// Capabilities probe so the frontend knows what's enabled
	mux.HandleFunc("GET /api/v1/k8s/capabilities", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]bool{
			"exec":         cfg.ExecEnabled,
			"writeActions": cfg.WriteEnabled,
		})
	})
}

type wsConfig struct {
	ExecEnabled         bool
	ExecAllowedCommands []string
	WriteEnabled        bool
	ProtectedNamespaces []string
}

// --- Pod log streaming (WebSocket) -------------------------------------------

func (h *WorkloadHandler) handlePodLogsWS(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")
	if !isNamespaceAuthorized(authUserFromContext(r.Context()), ns) {
		writeJSONError(w, http.StatusForbidden, "forbidden_namespace", "principal is not authorized to read logs in namespace "+ns)
		return
	}
	container := r.URL.Query().Get("container")
	follow := r.URL.Query().Get("follow") != "false"
	tailStr := r.URL.Query().Get("tail")

	var tailLines *int64
	if tailStr != "" {
		if n, err := strconv.ParseInt(tailStr, 10, 64); err == nil {
			tailLines = &n
		}
	} else {
		def := int64(200)
		tailLines = &def
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Error().Err(err).Msg("ws upgrade failed")
		return
	}
	defer conn.Close()
	ww := newWSWriter(conn)

	opts := &corev1.PodLogOptions{
		Follow:    follow,
		TailLines: tailLines,
	}
	if container != "" {
		opts.Container = container
	}

	stream, err := h.clientset.CoreV1().Pods(ns).GetLogs(name, opts).Stream(r.Context())
	if err != nil {
		_ = ww.writeJSON(map[string]string{"error": err.Error()})
		return
	}
	defer stream.Close()

	// Heartbeat: send periodic proof-of-life so the frontend knows the
	// stream is still connected even when the pod isn't writing logs.
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				if err := ww.writeJSON(map[string]string{
					"type": "heartbeat",
					"ts":   time.Now().Format(time.RFC3339),
				}); err != nil {
					return
				}
			}
		}
	}()

	// Read lines and send over WS
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 0, 64*1024), 256*1024)
	for scanner.Scan() {
		if err := ww.writeMessage(websocket.TextMessage, scanner.Bytes()); err != nil {
			break // client disconnected
		}
	}
	if err := scanner.Err(); err != nil {
		_ = ww.writeJSON(map[string]string{"error": err.Error()})
	}
	<-heartbeatDone
}

// --- Pod exec (WebSocket) ----------------------------------------------------

func (h *WorkloadHandler) handlePodExec(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")
	container := r.URL.Query().Get("container")
	command := r.URL.Query().Get("command")

	if command == "" {
		command = "/bin/sh"
	}

	// Validate command against allowlist
	if len(h.execAllowedCmds) > 0 {
		allowed := false
		for _, c := range h.execAllowedCmds {
			if c == command {
				allowed = true
				break
			}
		}
		if !allowed {
			http.Error(w, fmt.Sprintf("command %q not in allowed list", command), http.StatusForbidden)
			return
		}
	}

	// Check protected namespaces
	if h.isProtected(ns) {
		http.Error(w, fmt.Sprintf("namespace %q is protected", ns), http.StatusForbidden)
		return
	}
	if !isNamespaceAuthorized(authUserFromContext(r.Context()), ns) {
		http.Error(w, fmt.Sprintf("forbidden: not authorized for namespace %q", ns), http.StatusForbidden)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Error().Err(err).Msg("ws upgrade failed for exec")
		return
	}
	defer conn.Close()
	ww := newWSWriter(conn)

	// Write audit log
	h.writeAudit("system", "pod.exec", map[string]any{
		"namespace": ns, "pod": name, "container": container, "command": command,
	}, nil, "started")

	execReq := h.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(name).
		Namespace(ns).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   []string{command},
			Stdin:     true,
			Stdout:    true,
			Stderr:    true,
			TTY:       true,
		}, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(h.restConfig, "POST", execReq.URL())
	if err != nil {
		_ = ww.writeJSON(map[string]string{"error": err.Error()})
		return
	}

	wsStream := &wsStreamAdapter{conn: conn, ww: ww}

	err = exec.StreamWithContext(r.Context(), remotecommand.StreamOptions{
		Stdin:  wsStream,
		Stdout: wsStream,
		Stderr: wsStream,
		Tty:    true,
	})
	if err != nil {
		_ = ww.writeJSON(map[string]string{"error": err.Error()})
	}
}

// wsStreamAdapter adapts a WebSocket connection to io.Reader/io.Writer
// for use with remotecommand.StreamOptions. Writes go through wsWriter so
// stdout/stderr frames never race the error-path writeJSON.
type wsStreamAdapter struct {
	conn   *websocket.Conn
	ww     *wsWriter
	reader io.Reader
}

func (ws *wsStreamAdapter) Read(p []byte) (int, error) {
	if ws.reader == nil {
		_, r, err := ws.conn.NextReader()
		if err != nil {
			return 0, err
		}
		ws.reader = r
	}
	n, err := ws.reader.Read(p)
	if err == io.EOF {
		ws.reader = nil
		return n, nil
	}
	return n, err
}

func (ws *wsStreamAdapter) Write(p []byte) (int, error) {
	err := ws.ww.writeMessage(websocket.BinaryMessage, p)
	return len(p), err
}

// --- Write actions -----------------------------------------------------------

type actionRequest struct {
	Kind      string `json:"kind"`
	Group     string `json:"group"`
	Version   string `json:"version"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Replicas  *int32 `json:"replicas,omitempty"`
}

func (h *WorkloadHandler) handleScale(w http.ResponseWriter, r *http.Request) {
	var req actionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Replicas == nil {
		http.Error(w, "replicas required", http.StatusBadRequest)
		return
	}
	if *req.Replicas < 0 {
		http.Error(w, "replicas must be non-negative", http.StatusBadRequest)
		return
	}
	if h.isProtected(req.Namespace) {
		http.Error(w, fmt.Sprintf("namespace %q is protected", req.Namespace), http.StatusForbidden)
		return
	}
	if !isNamespaceAuthorized(authUserFromContext(r.Context()), req.Namespace) {
		http.Error(w, fmt.Sprintf("forbidden: not authorized for namespace %q", req.Namespace), http.StatusForbidden)
		return
	}

	ctx := r.Context()
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	var err error
	switch kind {
	case "", "deployment", "deployments":
		scale, getErr := h.clientset.AppsV1().Deployments(req.Namespace).GetScale(ctx, req.Name, metav1.GetOptions{})
		if getErr != nil {
			http.Error(w, getErr.Error(), statusFromK8sErr(getErr))
			return
		}
		scale.Spec.Replicas = *req.Replicas
		_, err = h.clientset.AppsV1().Deployments(req.Namespace).UpdateScale(ctx, req.Name, scale, metav1.UpdateOptions{})
	case "statefulset", "statefulsets":
		scale, getErr := h.clientset.AppsV1().StatefulSets(req.Namespace).GetScale(ctx, req.Name, metav1.GetOptions{})
		if getErr != nil {
			http.Error(w, getErr.Error(), statusFromK8sErr(getErr))
			return
		}
		scale.Spec.Replicas = *req.Replicas
		_, err = h.clientset.AppsV1().StatefulSets(req.Namespace).UpdateScale(ctx, req.Name, scale, metav1.UpdateOptions{})
	case "replicaset", "replicasets":
		scale, getErr := h.clientset.AppsV1().ReplicaSets(req.Namespace).GetScale(ctx, req.Name, metav1.GetOptions{})
		if getErr != nil {
			http.Error(w, getErr.Error(), statusFromK8sErr(getErr))
			return
		}
		scale.Spec.Replicas = *req.Replicas
		_, err = h.clientset.AppsV1().ReplicaSets(req.Namespace).UpdateScale(ctx, req.Name, scale, metav1.UpdateOptions{})
	default:
		http.Error(w, fmt.Sprintf("unsupported workload kind %q for scale", req.Kind), http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), statusFromK8sErr(err))
		return
	}

	h.writeAudit(authUserFromContext(ctx), "workload.scale", map[string]any{
		"kind": req.Kind, "namespace": req.Namespace, "name": req.Name,
	}, map[string]any{"replicas": *req.Replicas}, "success")

	writeJSON(w, map[string]any{"status": "scaled", "replicas": *req.Replicas})
}

func (h *WorkloadHandler) handleRestart(w http.ResponseWriter, r *http.Request) {
	var req actionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if h.isProtected(req.Namespace) {
		http.Error(w, fmt.Sprintf("namespace %q is protected", req.Namespace), http.StatusForbidden)
		return
	}
	if !isNamespaceAuthorized(authUserFromContext(r.Context()), req.Namespace) {
		http.Error(w, fmt.Sprintf("forbidden: not authorized for namespace %q", req.Namespace), http.StatusForbidden)
		return
	}

	ctx := r.Context()
	deploy, err := h.clientset.AppsV1().Deployments(req.Namespace).Get(ctx, req.Name, metav1.GetOptions{})
	if err != nil {
		http.Error(w, err.Error(), statusFromK8sErr(err))
		return
	}

	if deploy.Spec.Template.Annotations == nil {
		deploy.Spec.Template.Annotations = map[string]string{}
	}
	deploy.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = time.Now().Format(time.RFC3339)

	_, err = h.clientset.AppsV1().Deployments(req.Namespace).Update(ctx, deploy, metav1.UpdateOptions{})
	if err != nil {
		http.Error(w, err.Error(), statusFromK8sErr(err))
		return
	}

	h.writeAudit(authUserFromContext(ctx), "workload.restart", map[string]any{
		"kind": req.Kind, "namespace": req.Namespace, "name": req.Name,
	}, nil, "success")

	writeJSON(w, map[string]any{"status": "restarted"})
}

func (h *WorkloadHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	var req actionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if h.isProtected(req.Namespace) {
		http.Error(w, fmt.Sprintf("namespace %q is protected", req.Namespace), http.StatusForbidden)
		return
	}
	if !isNamespaceAuthorized(authUserFromContext(r.Context()), req.Namespace) {
		http.Error(w, fmt.Sprintf("forbidden: not authorized for namespace %q", req.Namespace), http.StatusForbidden)
		return
	}

	ctx := r.Context()
	gvr := gvrFromAction(req)
	var err error
	if req.Namespace != "" {
		err = h.dynamic.Resource(gvr).Namespace(req.Namespace).Delete(ctx, req.Name, metav1.DeleteOptions{})
	} else {
		err = h.dynamic.Resource(gvr).Delete(ctx, req.Name, metav1.DeleteOptions{})
	}
	if err != nil {
		http.Error(w, err.Error(), statusFromK8sErr(err))
		return
	}

	h.writeAudit(authUserFromContext(ctx), "workload.delete", map[string]any{
		"kind": req.Kind, "namespace": req.Namespace, "name": req.Name,
	}, nil, "success")

	writeJSON(w, map[string]any{"status": "deleted"})
}

// --- Helpers -----------------------------------------------------------------

// isNamespaceAuthorized enforces optional application-level authorization on
// mutating and exec operations (SEC-07).
//   - AUTH_ADMIN_USERS: comma-separated principals allowed on all namespaces.
//   - AUTH_ALLOWED_NAMESPACES: comma-separated namespaces non-admin principals
//     may act on. Empty means unrestricted (backwards compatible default).
func isNamespaceAuthorized(user, ns string) bool {
	admins := strings.TrimSpace(os.Getenv("AUTH_ADMIN_USERS"))
	allowedNS := strings.TrimSpace(os.Getenv("AUTH_ALLOWED_NAMESPACES"))
	if admins == "" && allowedNS == "" {
		return true
	}
	for _, raw := range strings.Split(admins, ",") {
		if a := strings.TrimSpace(raw); a != "" && strings.EqualFold(a, user) {
			return true
		}
	}
	if allowedNS == "" {
		return false
	}
	for _, raw := range strings.Split(allowedNS, ",") {
		if candidate := strings.TrimSpace(raw); candidate != "" && candidate == ns {
			return true
		}
	}
	return false
}

func (h *WorkloadHandler) isProtected(ns string) bool {
	for _, p := range h.protectedNS {
		if p == ns {
			return true
		}
	}
	return false
}

func (h *WorkloadHandler) writeAudit(actor, action string, target, request map[string]any, result string) {
	log.Info().
		Str("actor", actor).
		Str("action", action).
		Any("target", target).
		Any("request", request).
		Str("result", result).
		Msg("audit")
	if h.auditSink != nil {
		res := "workload"
		if ns, ok := target["namespace"].(string); ok && ns != "" {
			res = ns
			if name, ok := target["name"].(string); ok && name != "" {
				res = ns + "/" + name
			}
		}
		h.auditSink(actor, action, res, map[string]any{"target": target, "request": request, "result": result})
	}
}

func gvrFromAction(req actionRequest) schema.GroupVersionResource {
	group := req.Group
	if group == "core" {
		group = ""
	}
	return schema.GroupVersionResource{
		Group:    group,
		Version:  req.Version,
		Resource: req.Kind,
	}
}
