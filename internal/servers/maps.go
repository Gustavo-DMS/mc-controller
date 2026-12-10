package servers

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// Maps: each server gets a CronJob that renders its world with the BlueMap
// CLI into the shared maps volume (<volume>/<name>/), and the portal serves
// the result at /map/<name>/. The render reads the world volume read-only, so
// it works while the server sleeps.

//go:embed render.sh
var renderScript string

const (
	labelComponent = "app.kubernetes.io/component"
	componentMap   = "map"
	mapUID         = int64(1000) // the world's owner in itzg/minecraft-server
)

// ErrRendering: a render of this map is already running.
var ErrRendering = errors.New("a render is already running")

// MapsEnabled reports whether servers get maps (MAPS_CLAIM is set).
func (m *Manager) MapsEnabled() bool { return m.opts.MapsClaim != "" }

func mapCronJobName(server string) string { return server + "-map" }

func mapLabels(server string) map[string]string {
	return map[string]string{labelComponent: componentMap, labelServer: server}
}

// MapMinVersion is the oldest Minecraft version BlueMap can map.
const MapMinVersion = "1.13.2"

// MapSupported reports whether BlueMap can map a world of Minecraft version v.
// Unknown versions ("") get a try: the render script checks the world itself.
func MapSupported(v string) bool {
	major, minor, patch, ok := parseVersion(v)
	if !ok || major != 1 {
		return true // LATEST, snapshots, 26.x and anything unrecognized
	}
	return minor > 13 || (minor == 13 && patch >= 2)
}

// parseVersion reads "1.12.2" or "1.20.5-pre1" as 1, 12, 2.
func parseVersion(v string) (major, minor, patch int, ok bool) {
	v, _, _ = strings.Cut(strings.TrimSpace(v), "-")
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, 0, false
	}
	nums := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return 0, 0, 0, false
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], true
}

// mapMinecraftVersion is the version whose textures BlueMap should load: the
// modpack's, as looked up at creation, or the server's own. "" lets BlueMap
// use its newest.
func mapMinecraftVersion(sts *appsv1.StatefulSet) string {
	if v := sts.Annotations[annMinecraft]; v != "" {
		return v
	}
	switch v := sts.Annotations[annVersion]; strings.ToUpper(v) {
	case "", "LATEST", "SNAPSHOT":
		return ""
	default:
		return v
	}
}

// mapSchedule spreads the nightly renders between 03:00 and 05:59, by a hash
// of the name, so they don't all run at once.
func mapSchedule(server string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(server))
	n := h.Sum32() % 180
	return fmt.Sprintf("%d %d * * *", n%60, 3+n/60)
}

// BuildMapCronJob is the nightly render of sts's world. It's owned by the
// StatefulSet, so deleting the server deletes it (and its Jobs) too.
func BuildMapCronJob(sts *appsv1.StatefulSet, o Options) *batchv1.CronJob {
	name := sts.Name
	l := mapLabels(name)
	meta := map[string]string{labelManagedBy: managedBy}
	for k, v := range l {
		meta[k] = v
	}
	env := []corev1.EnvVar{{Name: "SERVER", Value: name}}
	if v := mapMinecraftVersion(sts); v != "" {
		env = append(env, corev1.EnvVar{Name: "MC_VERSION", Value: v})
	}
	mem := resource.MustParse("2Gi")
	var tz *string
	if o.MapTimeZone != "" {
		tz = ptr(o.MapTimeZone)
	}
	return &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:   mapCronJobName(name),
			Labels: meta,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "StatefulSet", Name: sts.Name, UID: sts.UID,
			}},
		},
		Spec: batchv1.CronJobSpec{
			Schedule:                   mapSchedule(name),
			TimeZone:                   tz,
			ConcurrencyPolicy:          batchv1.ForbidConcurrent,
			SuccessfulJobsHistoryLimit: ptr(int32(1)),
			FailedJobsHistoryLimit:     ptr(int32(1)),
			JobTemplate: batchv1.JobTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: l},
				Spec: batchv1.JobSpec{
					BackoffLimit: ptr(int32(1)),
					// A first render of a big modded world can take a while,
					// but not all day; and a Job stuck on a full quota gives up.
					ActiveDeadlineSeconds:   ptr(int64(3 * 3600)),
					TTLSecondsAfterFinished: ptr(int32(7 * 24 * 3600)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: l},
						Spec: corev1.PodSpec{
							RestartPolicy:                corev1.RestartPolicyNever,
							EnableServiceLinks:           ptr(false),
							AutomountServiceAccountToken: ptr(false),
							SecurityContext: &corev1.PodSecurityContext{
								RunAsUser:      ptr(mapUID),
								RunAsGroup:     ptr(mapUID),
								FSGroup:        ptr(mapUID),
								RunAsNonRoot:   ptr(true),
								SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
							},
							Containers: []corev1.Container{{
								Name:    "bluemap",
								Image:   o.MapImage,
								Command: []string{"sh", "-c", renderScript},
								Env:     env,
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: mem},
									// 2 render threads; a CPU limit keeps it off the players' cores.
									Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: mem},
								},
								SecurityContext: &corev1.SecurityContext{
									AllowPrivilegeEscalation: ptr(false),
									ReadOnlyRootFilesystem:   ptr(true),
									Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
								},
								VolumeMounts: []corev1.VolumeMount{
									{Name: "world", MountPath: "/world", ReadOnly: true},
									{Name: "maps", MountPath: "/maps"},
									{Name: "tmp", MountPath: "/tmp"},
								},
							}},
							Volumes: []corev1.Volume{
								{Name: "world", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: PVCName(name), ReadOnly: true}}},
								{Name: "maps", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: o.MapsClaim}}},
								{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
							},
						},
					},
				},
			},
		},
	}
}

// ModpackVersion looks up the Minecraft version of a modpack server
// (modpacks.Resolver via the caller).
type ModpackVersion func(ctx context.Context, t Type, modpack string) (string, error)

// SyncMaps gives every server a render CronJob matching the current settings
// (image, version), creating missing ones, and removes it from servers too
// old to map. Run at startup: it covers servers created before maps existed
// and BlueMap upgrades. Modpack servers created without their Minecraft
// version get it looked up with lookup (if not nil) and saved.
func (m *Manager) SyncMaps(ctx context.Context, lookup ModpackVersion) error {
	if !m.MapsEnabled() {
		return nil
	}
	stss, err := m.kc.AppsV1().StatefulSets(m.ns).List(ctx, metav1.ListOptions{LabelSelector: managedSelector})
	if err != nil {
		return err
	}
	var errs []error
	for i := range stss.Items {
		sts := &stss.Items[i]
		if lookup != nil {
			if err := m.backfillMinecraftVersion(ctx, sts, lookup); err != nil {
				errs = append(errs, fmt.Errorf("%s: minecraft version: %w", sts.Name, err))
			}
		}
		if err := m.ensureMapCronJob(ctx, sts); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", sts.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) backfillMinecraftVersion(ctx context.Context, sts *appsv1.StatefulSet, lookup ModpackVersion) error {
	a := sts.Annotations
	if a[annMinecraft] != "" || a[annModpack] == "" {
		return nil
	}
	v, err := lookup(ctx, Type(a[annType]), a[annModpack])
	if err != nil || v == "" {
		return err
	}
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{annMinecraft: v}}})
	updated, err := m.kc.AppsV1().StatefulSets(m.ns).Patch(ctx, sts.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return err
	}
	*sts = *updated
	return nil
}

func (m *Manager) ensureMapCronJob(ctx context.Context, sts *appsv1.StatefulSet) error {
	want := BuildMapCronJob(sts, m.opts)
	cjs := m.kc.BatchV1().CronJobs(m.ns)
	if !MapSupported(mapMinecraftVersion(sts)) {
		// Nothing to render, ever: the server's version can't change.
		err := cjs.Delete(ctx, want.Name, metav1.DeleteOptions{PropagationPolicy: ptr(metav1.DeletePropagationBackground)})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	have, err := cjs.Get(ctx, want.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = cjs.Create(ctx, want, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	have.Labels = want.Labels
	have.OwnerReferences = want.OwnerReferences
	have.Spec = want.Spec
	_, err = cjs.Update(ctx, have, metav1.UpdateOptions{})
	return err
}

// MapState is the latest render of a server's map.
type MapState string

const (
	MapIdle      MapState = ""
	MapRendering MapState = "rendering"
	MapFailed    MapState = "failed"
)

// MapState reports whether the server's map is rendering now, or whether its
// last render failed.
func (m *Manager) MapState(ctx context.Context, name string) (MapState, error) {
	jobs, err := m.mapJobs(ctx, name)
	if err != nil || len(jobs) == 0 {
		return MapIdle, err
	}
	last := jobs[len(jobs)-1]
	switch {
	case jobFinished(&last, batchv1.JobFailed):
		return MapFailed, nil
	case jobFinished(&last, batchv1.JobComplete):
		return MapIdle, nil
	}
	return MapRendering, nil
}

// RenderMap starts a render now, unless one is running.
func (m *Manager) RenderMap(ctx context.Context, name string) error {
	if !m.MapsEnabled() {
		return errors.New("maps are disabled")
	}
	sts, err := m.kc.AppsV1().StatefulSets(m.ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if v := mapMinecraftVersion(sts); !MapSupported(v) {
		return invalid("Maps need Minecraft %s or newer, and this server runs %s.", MapMinVersion, v)
	}
	if st, err := m.MapState(ctx, name); err != nil {
		return err
	} else if st == MapRendering {
		return ErrRendering
	}
	// Also brings the CronJob up to date, or creates it if it's missing.
	if err := m.ensureMapCronJob(ctx, sts); err != nil {
		return fmt.Errorf("map cronjob: %w", err)
	}
	cj := BuildMapCronJob(sts, m.opts)
	spec := cj.Spec.JobTemplate.Spec
	c := &spec.Template.Spec.Containers[0]
	// Render even if no region file changed since the last one.
	c.Env = append(c.Env, corev1.EnvVar{Name: "RENDER_ALWAYS", Value: "1"})
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cj.Name + "-" + strconv.FormatInt(time.Now().Unix(), 36),
			Labels:          cj.Spec.JobTemplate.Labels,
			OwnerReferences: cj.OwnerReferences,
		},
		Spec: spec,
	}
	_, err = m.kc.BatchV1().Jobs(m.ns).Create(ctx, job, metav1.CreateOptions{})
	return err
}

// mapJobs are the server's render Jobs, oldest first.
func (m *Manager) mapJobs(ctx context.Context, name string) ([]batchv1.Job, error) {
	sel := labels.SelectorFromSet(mapLabels(name)).String()
	list, err := m.kc.BatchV1().Jobs(m.ns).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return nil, err
	}
	jobs := list.Items
	sort.Slice(jobs, func(i, j int) bool {
		return jobs[i].CreationTimestamp.Before(&jobs[j].CreationTimestamp)
	})
	return jobs, nil
}

func jobFinished(j *batchv1.Job, t batchv1.JobConditionType) bool {
	for _, c := range j.Status.Conditions {
		if c.Type == t && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
