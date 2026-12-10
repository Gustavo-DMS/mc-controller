// Package servers creates, lists and controls Minecraft servers as
// StatefulSet + Service + PVC in one namespace.
package servers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

var (
	ErrNotFound = errors.New("server not found")
	ErrAsleep   = errors.New("server is asleep")
)

type Status string

const (
	Sleeping Status = "sleeping"
	Starting Status = "starting"
	Running  Status = "running"
	Stopping Status = "stopping"
	Blocked  Status = "blocked" // wants to run, but the pod can't be created (quota full)
)

// Server is what the UI shows.
type Server struct {
	Name      string
	Owner     string
	Type      Type
	TypeLabel string
	Version   string
	Modpack   string
	MemoryGiB int
	Java      string
	CreatedAt time.Time
	Address   string
	Status    Status
	UpSince   time.Time // when the server came online; zero unless Running
	Message   string    // why it's blocked, if it is
	Players   string    // filled in by the caller when the server is running
	Mods      []string
	Props     []string // custom server.properties lines, key=value
	// MinecraftVersion is the version it runs, when known: its own, or its
	// modpack's. "" for LATEST/SNAPSHOT and modpacks never looked up.
	MinecraftVersion string
}

// Mappable: BlueMap can map this server's world (or might: version unknown).
func (s Server) Mappable() bool { return MapSupported(s.MinecraftVersion) }

func (s Server) Modded() bool { ti, _ := typeInfo(s.Type); return ti.Modpack }

// SupportsMods: the server takes a Modrinth mod/plugin list.
func (s Server) SupportsMods() bool { return SupportsMods(s.Type) }

// ModsNoun is what the list holds for this server type.
func (s Server) ModsNoun() string {
	if s.Type == Paper {
		return "plugins"
	}
	return "mods"
}

// ModsText is the list one per line, for the edit box.
func (s Server) ModsText() string { return strings.Join(s.Mods, "\n") }

// PropsText is the custom server.properties, one per line, for the edit box.
func (s Server) PropsText() string { return strings.Join(s.Props, "\n") }

type Manager struct {
	kc   kubernetes.Interface
	ns   string
	opts Options
}

func NewManager(kc kubernetes.Interface, namespace string, opts Options) *Manager {
	return &Manager{kc: kc, ns: namespace, opts: opts}
}

var managedSelector = labels.SelectorFromSet(labels.Set{labelManagedBy: managedBy}).String()

// List returns every managed server, sorted by name.
func (m *Manager) List(ctx context.Context) ([]Server, error) {
	stss, err := m.kc.AppsV1().StatefulSets(m.ns).List(ctx, metav1.ListOptions{LabelSelector: managedSelector})
	if err != nil {
		return nil, err
	}
	pods, err := m.kc.CoreV1().Pods(m.ns).List(ctx, metav1.ListOptions{LabelSelector: managedSelector})
	if err != nil {
		return nil, err
	}
	podByServer := map[string]*corev1.Pod{}
	for i := range pods.Items {
		p := &pods.Items[i]
		podByServer[p.Labels[labelServer]] = p
	}
	out := make([]Server, 0, len(stss.Items))
	for i := range stss.Items {
		sts := &stss.Items[i]
		s := m.toServer(sts, podByServer[sts.Name])
		if s.Status == Blocked || (s.Status == Starting && podByServer[sts.Name] == nil) {
			m.explainMissingPod(ctx, &s)
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Get returns one server.
func (m *Manager) Get(ctx context.Context, name string) (Server, error) {
	sts, err := m.kc.AppsV1().StatefulSets(m.ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return Server{}, ErrNotFound
		}
		return Server{}, err
	}
	if sts.Labels[labelManagedBy] != managedBy {
		return Server{}, ErrNotFound
	}
	pod, err := m.kc.CoreV1().Pods(m.ns).Get(ctx, podName(name), metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return Server{}, err
		}
		pod = nil
	}
	s := m.toServer(sts, pod)
	if s.Status == Starting && pod == nil {
		m.explainMissingPod(ctx, &s)
	}
	return s, nil
}

func (m *Manager) toServer(sts *appsv1.StatefulSet, pod *corev1.Pod) Server {
	a := sts.Annotations
	mem, _ := strconv.Atoi(a[annMemory])
	created, _ := time.Parse(time.RFC3339, a[annCreatedAt])
	ti, _ := typeInfo(Type(a[annType]))
	s := Server{
		Name:      sts.Name,
		Owner:     a[annOwner],
		Type:      Type(a[annType]),
		TypeLabel: ti.Label,
		Version:   a[annVersion],
		Modpack:   a[annModpack],
		MemoryGiB: mem,
		Java:      a[annJava],
		CreatedAt: created,
		Address:   sts.Name + "." + m.opts.Domain,

		MinecraftVersion: mapMinecraftVersion(sts),
	}
	for _, c := range sts.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == envMods && e.Value != "" {
				s.Mods = strings.Split(e.Value, ",")
			}
			if e.Name == envProps && e.Value != "" {
				s.Props = strings.Split(e.Value, "\n")
			}
		}
	}
	want := sts.Spec.Replicas != nil && *sts.Spec.Replicas > 0
	switch {
	case !want && pod == nil:
		s.Status = Sleeping
	case !want:
		s.Status = Stopping
	case pod == nil:
		s.Status = Starting
	case pod.DeletionTimestamp != nil:
		s.Status = Stopping
	case podReady(pod):
		s.Status = Running
		s.UpSince = readySince(pod)
	default:
		s.Status = Starting
	}
	return s
}

// explainMissingPod turns "wants to run but has no pod" into Blocked when the
// StatefulSet controller reports it can't create the pod (usually the quota).
func (m *Manager) explainMissingPod(ctx context.Context, s *Server) {
	evs, err := m.kc.CoreV1().Events(m.ns).List(ctx, metav1.ListOptions{
		FieldSelector: fields.Set{
			"involvedObject.kind": "StatefulSet",
			"involvedObject.name": s.Name,
			"reason":              "FailedCreate",
		}.String(),
	})
	if err != nil {
		return
	}
	for _, e := range evs.Items {
		last := e.LastTimestamp.Time
		if last.IsZero() {
			last = e.EventTime.Time
		}
		if time.Since(last) < 2*time.Minute {
			s.Status = Blocked
			s.Message = "Not enough memory left for this server. Stop another server first."
			return
		}
	}
}

// readySince is when the pod last turned Ready, i.e. when the server came online.
func readySince(p *corev1.Pod) time.Time {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return c.LastTransitionTime.Time
		}
	}
	return time.Time{}
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// CountOwned counts the servers owned by user.
func (m *Manager) CountOwned(ctx context.Context, user string) (int, error) {
	list, err := m.kc.AppsV1().StatefulSets(m.ns).List(ctx, metav1.ListOptions{LabelSelector: managedSelector})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range list.Items {
		if s.Annotations[annOwner] == user {
			n++
		}
	}
	return n, nil
}

// Create creates the Service and the (sleeping) StatefulSet.
func (m *Manager) Create(ctx context.Context, r *Request) error {
	r.PickJava("") // the caller normally has already, with the modpack's version
	// A world left behind under this name would be silently reused.
	if _, err := m.kc.CoreV1().PersistentVolumeClaims(m.ns).Get(ctx, PVCName(r.Name), metav1.GetOptions{}); err == nil {
		return invalid("The name %q still has an old world attached. Pick another name.", r.Name)
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	svcs := m.kc.CoreV1().Services(m.ns)
	if _, err := svcs.Create(ctx, BuildService(r, m.opts), metav1.CreateOptions{}); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return invalid("The name %q is taken.", r.Name)
		}
		return fmt.Errorf("create service: %w", err)
	}
	sts, err := m.kc.AppsV1().StatefulSets(m.ns).Create(ctx, BuildStatefulSet(r, m.opts), metav1.CreateOptions{})
	if err != nil {
		_ = svcs.Delete(context.WithoutCancel(ctx), r.Name, metav1.DeleteOptions{})
		if apierrors.IsAlreadyExists(err) {
			return invalid("The name %q is taken.", r.Name)
		}
		return fmt.Errorf("create statefulset: %w", err)
	}
	if m.MapsEnabled() {
		// Not fatal: the server works without a map, and SyncMaps at the
		// next controller start (or "Render now") creates it.
		if err := m.ensureMapCronJob(ctx, sts); err != nil {
			return &MapError{err}
		}
	}
	return nil
}

// MapError: the server was created, but its map CronJob wasn't.
type MapError struct{ Err error }

func (e *MapError) Error() string { return "create map cronjob: " + e.Err.Error() }
func (e *MapError) Unwrap() error { return e.Err }

// Scale sets the server's replicas (0 = asleep, 1 = awake). mc-router still
// puts an awake server back to sleep once it has been idle.
func (m *Manager) Scale(ctx context.Context, name string, replicas int32) error {
	_, err := m.kc.AppsV1().StatefulSets(m.ns).UpdateScale(ctx, name, &autoscalingv1.Scale{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: m.ns},
		Spec:       autoscalingv1.ScaleSpec{Replicas: replicas},
	}, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		return ErrNotFound
	}
	return err
}

// SetMods replaces the server's Modrinth mod/plugin list.
func (m *Manager) SetMods(ctx context.Context, name string, mods []string) error {
	return m.setEnv(ctx, name, envMods, strings.Join(mods, ","))
}

// SetProperties replaces the server's custom server.properties lines.
func (m *Manager) SetProperties(ctx context.Context, name string, props []string) error {
	return m.setEnv(ctx, name, envProps, strings.Join(props, "\n"))
}

// SetJava switches the server to another Java version's image.
func (m *Manager) SetJava(ctx context.Context, name, java string) error {
	if !ValidJava(java) {
		return invalid("Unknown Java version.")
	}
	return m.patchTemplate(ctx, name, map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{annJava: java}},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": containerName, "image": JavaImage(java)}},
		}}},
	})
}

// setEnv sets one env var on the server container, or removes it when value
// is empty.
func (m *Manager) setEnv(ctx context.Context, name, key, value string) error {
	entry := map[string]any{"name": key, "value": value}
	if value == "" {
		entry = map[string]any{"name": key, "$patch": "delete"}
	}
	return m.patchTemplate(ctx, name, map[string]any{
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": containerName, "env": []any{entry}}},
		}}},
	})
}

// patchTemplate applies a strategic merge patch that changes the pod
// template. A running server restarts with it; a sleeping one uses it when it
// wakes. A pod that isn't ready (crash-looping, say on the wrong Java) is
// deleted: the StatefulSet's rolling update waits for it to become ready
// first, which it never would.
func (m *Manager) patchTemplate(ctx context.Context, name string, p map[string]any) error {
	patch, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = m.kc.AppsV1().StatefulSets(m.ns).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	pod, err := m.kc.CoreV1().Pods(m.ns).Get(ctx, podName(name), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if pod.DeletionTimestamp == nil && !podReady(pod) {
		err = m.kc.CoreV1().Pods(m.ns).Delete(ctx, pod.Name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("restart stuck pod: %w", err)
		}
	}
	return nil
}

// Delete removes the server and its world. Its map CronJob and Jobs go with
// the StatefulSet (owner references); the map's files are the caller's.
func (m *Manager) Delete(ctx context.Context, name string) error {
	bg := metav1.DeletePropagationBackground
	opts := metav1.DeleteOptions{PropagationPolicy: &bg}
	if err := m.kc.AppsV1().StatefulSets(m.ns).Delete(ctx, name, opts); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete statefulset: %w", err)
	}
	if err := m.kc.CoreV1().Services(m.ns).Delete(ctx, name, opts); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete service: %w", err)
	}
	// pvc-protection keeps the volume until the pod is gone.
	if err := m.kc.CoreV1().PersistentVolumeClaims(m.ns).Delete(ctx, PVCName(name), opts); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete world: %w", err)
	}
	return nil
}

// Logs follows the server's console output, starting with the last tail lines.
func (m *Manager) Logs(ctx context.Context, name string, tail int64) (io.ReadCloser, error) {
	pod, err := m.kc.CoreV1().Pods(m.ns).Get(ctx, podName(name), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, ErrAsleep
	}
	if err != nil {
		return nil, err
	}
	if pod.Status.Phase == corev1.PodPending {
		return nil, ErrAsleep
	}
	return m.kc.CoreV1().Pods(m.ns).GetLogs(podName(name), &corev1.PodLogOptions{
		Container: containerName,
		Follow:    true,
		TailLines: &tail,
	}).Stream(ctx)
}

// GameAddr is the server's in-cluster game address, for status pings.
func (m *Manager) GameAddr(name string) string {
	return fmt.Sprintf("%s.%s.svc:%d", name, m.ns, gamePort)
}

// RCON returns the address and password of the server's console.
func (m *Manager) RCON(ctx context.Context, name string) (addr, password string, err error) {
	sts, err := m.kc.AppsV1().StatefulSets(m.ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	for _, c := range sts.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == envRCONPass {
				return fmt.Sprintf("%s.%s.svc:%d", name, m.ns, rconPort), e.Value, nil
			}
		}
	}
	return "", "", errors.New("server has no RCON password")
}

// Quota is the namespace's memory budget, in GiB.
type Quota struct {
	UsedGiB, HardGiB float64
}

func (q Quota) Percent() int {
	if q.HardGiB == 0 {
		return 0
	}
	return int(q.UsedGiB / q.HardGiB * 100)
}

// Quota reads the ResourceQuota's limits.memory; zero if there's none.
func (m *Manager) Quota(ctx context.Context, name string) (Quota, error) {
	rq, err := m.kc.CoreV1().ResourceQuotas(m.ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Quota{}, nil
	}
	if err != nil {
		return Quota{}, err
	}
	const gib = 1 << 30
	hard := rq.Status.Hard[corev1.ResourceLimitsMemory]
	used := rq.Status.Used[corev1.ResourceLimitsMemory]
	return Quota{UsedGiB: float64(used.Value()) / gib, HardGiB: float64(hard.Value()) / gib}, nil
}
