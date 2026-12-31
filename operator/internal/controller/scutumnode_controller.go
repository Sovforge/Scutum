package controller

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	scutumv1alpha1 "github.com/sovforge/scutum-operator/api/v1alpha1"
	"github.com/sovforge/scutum-operator/internal/hubclient"
)

// ScutumNodeReconciler reconciles ScutumNode objects.
type ScutumNodeReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=scutum.io,resources=scutumnodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=scutum.io,resources=scutumnodes/status,verbs=update;patch
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services;configmaps;secrets,verbs=get;list;watch;create;update;patch;delete

// Reconcile is the main reconciliation loop for ScutumNode.
func (r *ScutumNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	node := &scutumv1alpha1.ScutumNode{}
	if err := r.Get(ctx, req.NamespacedName, node); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	logger.Info("reconciling ScutumNode", "name", node.Name, "namespace", node.Namespace)

	// 1. Look up referenced ScutumHub
	hub := &scutumv1alpha1.ScutumHub{}
	if err := r.Get(ctx, types.NamespacedName{Name: node.Spec.HubRef.Name, Namespace: node.Namespace}, hub); err != nil {
		if errors.IsNotFound(err) {
			logger.Info("ScutumHub not found, requeuing", "hub", node.Spec.HubRef.Name)
			return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
		}
		return ctrl.Result{}, err
	}

	if !hub.Status.Ready {
		logger.Info("ScutumHub not ready, requeuing", "hub", hub.Name)
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	// 2. Enrollment phase — only when NodeID is not yet known
	if node.Status.Phase == "" || node.Status.Phase == "Error" && node.Status.NodeID == "" {
		result, err := r.enroll(ctx, node, hub)
		if err != nil {
			return r.setNodeError(ctx, node, "Enrollment", err)
		}
		if result.RequeueAfter > 0 {
			return result, nil
		}
	}

	image := node.Spec.Image
	if image == "" {
		image = "ghcr.io/sovforge/scutum:latest"
	}

	// 3. ConfigMap for edge node
	if err := r.reconcileNodeConfigMap(ctx, node); err != nil {
		return r.setNodeError(ctx, node, "ConfigMap", err)
	}

	// 4. ClusterIP Service for edge node API
	if err := r.reconcileNodeService(ctx, node); err != nil {
		return r.setNodeError(ctx, node, "Service", err)
	}

	// 5. StatefulSet
	if _, err := ensureSetupCode(ctx, r.Client, node.Namespace, node.Name); err != nil {
		return r.setNodeError(ctx, node, "SetupCode", err)
	}
	if err := r.reconcileNodeStatefulSet(ctx, node, image); err != nil {
		return r.setNodeError(ctx, node, "StatefulSet", err)
	}

	// 6. Check StatefulSet readiness
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, types.NamespacedName{Name: node.Name, Namespace: node.Namespace}, sts); err != nil {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	stsReady := sts.Status.ReadyReplicas > 0

	// 7. If StatefulSet is ready and we are in Enrolling phase, perform setup call
	if stsReady && node.Status.Phase == "Enrolling" {
		if err := r.setupEdgeNode(ctx, node, hub); err != nil {
			// Setup failed — log and requeue; don't error-out permanently
			logger.Error(err, "edge setup call failed, will retry")
			return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
		}
	}

	// 8. Update status
	phase := node.Status.Phase
	ready := false
	if phase == "Running" {
		ready = true
	} else if stsReady && phase == "Configuring" {
		// Poll hub to see if node address is no longer "pending"
		if r.checkNodeConnected(ctx, node, hub) {
			phase = "Running"
			ready = true
		}
	}

	patch := client.MergeFrom(node.DeepCopy())
	node.Status.Ready = ready
	node.Status.Phase = phase
	node.Status.ObservedGeneration = node.Generation
	if err := r.Status().Patch(ctx, node, patch); err != nil {
		return ctrl.Result{}, err
	}

	if !ready {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	return ctrl.Result{}, nil
}

// SetupWithManager registers the controller with the manager.
func (r *ScutumNodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&scutumv1alpha1.ScutumNode{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Secret{}).
		Complete(r)
}

// enroll registers the node with the hub and creates the bootstrap secret.
func (r *ScutumNodeReconciler) enroll(ctx context.Context, node *scutumv1alpha1.ScutumNode, hub *scutumv1alpha1.ScutumHub) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// A one-time join token is created once and kept in the bootstrap
	// Secret until the edge has used it.
	secretName := node.Name + "-bootstrap"
	existing := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: node.Namespace}, existing); err == nil && len(existing.Data["join_token"]) > 0 {
		return r.setPhase(ctx, node, "Enrolling")
	}

	username, password, err := r.hubAdminCreds(ctx, hub)
	if err != nil {
		return ctrl.Result{}, err
	}
	hubClient := hubclient.New(true) // always skip verify for operator-internal calls
	apiBase := hub.Status.APIEndpoint
	token, err := hubClient.Login(ctx, apiBase, username, password)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("hub login: %w", err)
	}
	joinToken, err := hubClient.CreateJoinToken(ctx, apiBase, token, apiBase)
	if err != nil {
		return ctrl.Result{}, err
	}

	bootstrapSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: node.Namespace}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, bootstrapSecret, func() error {
		bootstrapSecret.StringData = map[string]string{
			"hub_api_base": apiBase,
			"join_token":   joinToken,
		}
		return controllerutil.SetControllerReference(node, bootstrapSecret, r.Scheme)
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("create bootstrap secret: %w", err)
	}
	logger.Info("created join token for edge", "node", node.Spec.NodeName)
	return r.setPhase(ctx, node, "Enrolling")
}

func (r *ScutumNodeReconciler) setPhase(ctx context.Context, node *scutumv1alpha1.ScutumNode, phase string) (ctrl.Result, error) {
	if node.Status.Phase == phase {
		return ctrl.Result{}, nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	node.Status.Phase = phase
	return ctrl.Result{}, r.Status().Patch(ctx, node, patch)
}

// hubAdminCreds reads the username and password from the hub's AdminSecret.
func (r *ScutumNodeReconciler) hubAdminCreds(ctx context.Context, hub *scutumv1alpha1.ScutumHub) (string, string, error) {
	sec := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: hub.Spec.AdminSecret, Namespace: hub.Namespace}, sec); err != nil {
		return "", "", fmt.Errorf("get admin secret %s: %w", hub.Spec.AdminSecret, err)
	}
	u, p := string(sec.Data["username"]), string(sec.Data["password"])
	if u == "" || p == "" {
		return "", "", fmt.Errorf("admin secret %s missing username or password keys", hub.Spec.AdminSecret)
	}
	return u, p, nil
}

// setupEdgeNode runs the edge's first-run setup with its join token: the
// edge enrolls itself with the hub (WireGuard keys, mesh address, HMAC key
// all come from the token exchange). Its recovery shares are stored in
// "<node>-recovery-shares", with no owner reference so deleting the
// ScutumNode keeps them.
func (r *ScutumNodeReconciler) setupEdgeNode(ctx context.Context, node *scutumv1alpha1.ScutumNode, hub *scutumv1alpha1.ScutumHub) error {
	logger := log.FromContext(ctx)

	bootstrapSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: node.Name + "-bootstrap", Namespace: node.Namespace}, bootstrapSecret); err != nil {
		return fmt.Errorf("get bootstrap secret: %w", err)
	}
	joinToken := string(bootstrapSecret.Data["join_token"])

	edgeURL := r.edgeURL(node)
	if !r.isEdgeHealthy(ctx, edgeURL) {
		logger.Info("edge node API not yet healthy, will retry", "url", edgeURL)
		return fmt.Errorf("edge API not ready")
	}
	if r.isEdgeSetupDone(ctx, edgeURL) {
		_, err := r.setPhase(ctx, node, "Configuring")
		return err
	}

	username, password, err := r.hubAdminCreds(ctx, hub)
	if err != nil {
		return err
	}
	setupCode, err := ensureSetupCode(ctx, r.Client, node.Namespace, node.Name)
	if err != nil {
		return err
	}
	nodeID, shares, err := hubclient.New(true).SetupRemote(ctx, edgeURL, joinToken, username, password, setupCode)
	if err != nil {
		if strings.Contains(err.Error(), "token") {
			// Expired or already used: drop it so the next reconcile
			// creates a new one.
			patch := client.MergeFrom(bootstrapSecret.DeepCopy())
			delete(bootstrapSecret.Data, "join_token")
			_ = r.Patch(ctx, bootstrapSecret, patch)
			_, _ = r.setPhase(ctx, node, "")
		}
		return err
	}

	data := map[string][]byte{
		"README": []byte("Scutum KMS recovery shares for this edge node. Any 2 of the 3 recover its master key. Copy them somewhere safe, outside the cluster."),
	}
	for i, sh := range shares {
		data[fmt.Sprintf("share-%d", i+1)] = []byte(sh)
	}
	rec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      node.Name + "-recovery-shares",
			Namespace: node.Namespace,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "scutum-operator", "scutum.io/node": node.Name},
		},
		Data: data,
	}
	for attempt := 0; ; attempt++ {
		err = r.Create(ctx, rec)
		if err == nil || attempt == 4 {
			break
		}
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	if err != nil {
		logger.Error(err, "edge set up, but storing its recovery shares failed")
	}

	logger.Info("edge node joined the hub", "nodeID", nodeID)
	patch := client.MergeFrom(node.DeepCopy())
	node.Status.NodeID = nodeID
	node.Status.Phase = "Configuring"
	return r.Status().Patch(ctx, node, patch)
}

// edgeURL is the edge pod's API address (headless Service DNS). Edges serve
// HTTPS with the certificate their tls-init container generates.
func (r *ScutumNodeReconciler) edgeURL(node *scutumv1alpha1.ScutumNode) string {
	return fmt.Sprintf("https://%s-0.%s.%s.svc.cluster.local:8080", node.Name, node.Name, node.Namespace)
}

// edgeHTTP talks to edge pods, which use a self-signed certificate.
var edgeHTTP = &http.Client{
	Timeout:   5 * time.Second,
	Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}}, //nolint:gosec
}

// isEdgeHealthy returns true when GET /api/health returns 200.
func (r *ScutumNodeReconciler) isEdgeHealthy(ctx context.Context, edgeURL string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, edgeURL+"/api/health", nil)
	if err != nil {
		return false
	}
	resp, err := edgeHTTP.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// isEdgeSetupDone returns true when the edge reports setup is complete.
func (r *ScutumNodeReconciler) isEdgeSetupDone(ctx context.Context, edgeURL string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, edgeURL+"/api/setup/status", nil)
	if err != nil {
		return false
	}
	resp, err := edgeHTTP.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var result struct {
		Complete bool `json:"complete"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false
	}
	return result.Complete
}

// checkNodeConnected polls the hub to see if the node's address is no longer "pending".
func (r *ScutumNodeReconciler) checkNodeConnected(ctx context.Context, node *scutumv1alpha1.ScutumNode, hub *scutumv1alpha1.ScutumHub) bool {
	adminSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      hub.Spec.AdminSecret,
		Namespace: hub.Namespace,
	}, adminSecret); err != nil {
		return false
	}
	username := string(adminSecret.Data["username"])
	password := string(adminSecret.Data["password"])

	hubCl := hubclient.New(true)
	token, err := hubCl.Login(ctx, hub.Status.APIEndpoint, username, password)
	if err != nil {
		return false
	}
	nodes, err := hubCl.GetNodes(ctx, hub.Status.APIEndpoint, token)
	if err != nil {
		return false
	}
	for _, n := range nodes {
		if n.ID == node.Status.NodeID {
			return n.Address != "" && (n.Status == "" || n.Status == "approved")
		}
	}
	return false
}

// --- sub-reconcilers for edge node resources ---

func (r *ScutumNodeReconciler) reconcileNodeConfigMap(ctx context.Context, node *scutumv1alpha1.ScutumNode) error {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      node.Name,
			Namespace: node.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Data = map[string]string{
			"DATA_DIR":    "/data",
			"SECRETS_DIR": "/secrets",
			"PORT":        "8080",
			"LOG_LEVEL":   "info",
			// Written by the tls-init container. The hub relays to and pushes
			// config to edges over HTTPS.
			"CERT_FILE": "/secrets/server.crt",
			"KEY_FILE":  "/secrets/server.key",
		}
		return controllerutil.SetControllerReference(node, cm, r.Scheme)
	})
	return err
}

func (r *ScutumNodeReconciler) reconcileNodeService(ctx context.Context, node *scutumv1alpha1.ScutumNode) error {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      node.Name,
			Namespace: node.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		svc.Spec.ClusterIP = corev1.ClusterIPNone // headless for stable DNS
		svc.Spec.Selector = map[string]string{"app": node.Name}
		svc.Spec.Ports = []corev1.ServicePort{
			{
				Name:       "api",
				Port:       8080,
				TargetPort: intstr.FromInt(8080),
				Protocol:   corev1.ProtocolTCP,
			},
		}
		return controllerutil.SetControllerReference(node, svc, r.Scheme)
	})
	return err
}

func (r *ScutumNodeReconciler) reconcileNodeStatefulSet(ctx context.Context, node *scutumv1alpha1.ScutumNode, image string) error {
	replicas := int32(1)

	privEsc := true
	secCtx := &corev1.SecurityContext{
		RunAsUser: int64Ptr(0),
		Capabilities: &corev1.Capabilities{
			Add:  []corev1.Capability{"NET_ADMIN"},
			Drop: []corev1.Capability{"ALL"},
		},
		AllowPrivilegeEscalation: &privEsc,
	}

	envFrom := []corev1.EnvFromSource{
		{
			ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: node.Name},
			},
		},
	}

	volumeMounts := []corev1.VolumeMount{
		{Name: "data", MountPath: "/data"},
		{Name: "secrets", MountPath: "/secrets"},
		{Name: "dev-net-tun", MountPath: "/dev/net/tun"},
	}

	volumes := []corev1.Volume{
		{
			Name: "dev-net-tun",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: "/dev/net/tun",
					Type: hostPathTypePtr(corev1.HostPathCharDev),
				},
			},
		},
	}

	// TLS init container
	initContainers := []corev1.Container{
		{
			Name:  "tls-init",
			Image: "alpine:3.21",
			Command: []string{"sh", "-c", fmt.Sprintf(`
if [ -f /secrets/server.crt ] && [ -f /secrets/server.key ]; then
  echo "TLS cert already present, skipping generation."
  exit 0
fi
apk add --no-cache openssl >/dev/null 2>&1
openssl req -x509 -newkey rsa:4096 \
  -keyout /secrets/server.key \
  -out /secrets/server.crt \
  -days 3650 -nodes \
  -subj "/CN=%s" \
  -addext "subjectAltName=DNS:%s,DNS:%s.%s.svc.cluster.local,IP:127.0.0.1"
echo "TLS cert generated."
`, node.Name, node.Name, node.Name, node.Namespace)},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "secrets", MountPath: "/secrets"},
			},
		},
	}

	// Probes
	livenessProbe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path:   "/api/health",
				Port:   intstr.FromString("api"),
				Scheme: corev1.URISchemeHTTPS,
			},
		},
		InitialDelaySeconds: 15,
		PeriodSeconds:       30,
		TimeoutSeconds:      5,
		FailureThreshold:    3,
	}
	readinessProbe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path:   "/api/health",
				Port:   intstr.FromString("api"),
				Scheme: corev1.URISchemeHTTPS,
			},
		},
		InitialDelaySeconds: 10,
		PeriodSeconds:       10,
		TimeoutSeconds:      3,
		FailureThreshold:    3,
	}

	dataSize := node.Spec.Storage.DataSize
	if dataSize == "" {
		dataSize = "2Gi"
	}
	secretsSize := node.Spec.Storage.SecretsSize
	if secretsSize == "" {
		secretsSize = "256Mi"
	}

	dataPVC := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(dataSize),
				},
			},
		},
	}
	secretsPVC := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "secrets"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(secretsSize),
				},
			},
		},
	}
	if node.Spec.Storage.StorageClass != "" {
		dataPVC.Spec.StorageClassName = &node.Spec.Storage.StorageClass
		secretsPVC.Spec.StorageClassName = &node.Spec.Storage.StorageClass
	}

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      node.Name,
			Namespace: node.Namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sts, func() error {
		sts.Spec.Replicas = &replicas
		sts.Spec.ServiceName = node.Name
		sts.Spec.Selector = &metav1.LabelSelector{
			MatchLabels: map[string]string{"app": node.Name},
		}
		sts.Spec.Template = corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{"app": node.Name},
			},
			Spec: corev1.PodSpec{
				SecurityContext: &corev1.PodSecurityContext{
					RunAsUser:  int64Ptr(0),
					RunAsGroup: int64Ptr(0),
					FSGroup:    int64Ptr(0),
				},
				InitContainers: initContainers,
				Containers: []corev1.Container{
					{
						Name:            "scutum",
						Image:           image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Ports: []corev1.ContainerPort{
							{Name: "api", ContainerPort: 8080, Protocol: corev1.ProtocolTCP},
						},
						EnvFrom:         envFrom,
						Env:             []corev1.EnvVar{setupCodeEnv(node.Name)},
						VolumeMounts:    volumeMounts,
						SecurityContext: secCtx,
						LivenessProbe:   livenessProbe,
						ReadinessProbe:  readinessProbe,
						Resources:       node.Spec.Resources,
					},
				},
				Volumes: volumes,
			},
		}
		sts.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{dataPVC, secretsPVC}
		return controllerutil.SetControllerReference(node, sts, r.Scheme)
	})
	return err
}

// setNodeError updates the node status to Error and returns a requeue result.
func (r *ScutumNodeReconciler) setNodeError(ctx context.Context, node *scutumv1alpha1.ScutumNode, component string, err error) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Error(err, "reconcile error", "component", component)
	patch := client.MergeFrom(node.DeepCopy())
	node.Status.Phase = "Error"
	_ = r.Status().Patch(ctx, node, patch)
	return ctrl.Result{RequeueAfter: 15 * time.Second}, err
}
