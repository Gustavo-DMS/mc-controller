package servers

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Labels and annotations on everything the controller creates. The owner is an
// annotation, not a label: Authelia usernames may hold characters label values can't.
const (
	labelManagedBy = "app.kubernetes.io/managed-by"
	managedBy      = "mc-controller"
	labelServer    = "minecraft.gustavodms.com.br/server"

	annPrefix     = "minecraft.gustavodms.com.br/"
	annOwner      = annPrefix + "owner"
	annType       = annPrefix + "type"
	annVersion    = annPrefix + "version"
	annModpack    = annPrefix + "modpack"
	annMemory     = annPrefix + "memory-gib"
	annJava       = annPrefix + "java"
	annMinecraft  = annPrefix + "minecraft-version" // a modpack's, when known
	annCreatedAt  = annPrefix + "created-at"
	annRouterHost = "mc-router.itzg.me/externalServerName"
	annRouterWait = "mc-router.itzg.me/autoScaleWaitTimeout"

	containerName = "minecraft"
	gamePort      = 25565
	rconPort      = 25575
	envRCONPass   = "RCON_PASSWORD"
	envMods       = "MODRINTH_PROJECTS"
	envProps      = "CUSTOM_SERVER_PROPERTIES" // newline-separated key=value
)

// Options are the cluster-side settings for new servers.
type Options struct {
	Domain       string
	StorageClass string
	StorageSize  resource.Quantity
	CFSecret     string

	// Maps (maps.go). MapsClaim empty = no maps.
	MapsClaim   string // shared PVC the renders write to
	MapImage    string // BlueMap CLI image
	MapTimeZone string // for the nightly schedule; "" = the cluster's
}

func selectorLabels(name string) map[string]string {
	return map[string]string{labelManagedBy: managedBy, labelServer: name}
}

func annotations(r *Request) map[string]string {
	a := map[string]string{
		annOwner:     r.Owner,
		annType:      string(r.Type),
		annVersion:   r.Version,
		annModpack:   r.Modpack,
		annMemory:    itoa(r.MemoryGiB),
		annJava:      r.Java,
		annCreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if r.MCVersion != "" {
		a[annMinecraft] = r.MCVersion
	}
	return a
}

// BuildService is the Service mc-router routes <name>.<domain> to.
// mc-router requires the Service, the StatefulSet and its serviceName to share
// the name, and picks the port named "minecraft".
func BuildService(r *Request, o Options) *corev1.Service {
	ann := annotations(r)
	ann[annRouterHost] = r.Name + "." + o.Domain
	// Covers mc-router's wake hold: modpacks take minutes to boot.
	ann[annRouterWait] = "5m"
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: r.Name, Labels: selectorLabels(r.Name), Annotations: ann},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: selectorLabels(r.Name),
			Ports: []corev1.ServicePort{
				{Name: "minecraft", Port: gamePort, TargetPort: intstr.FromString("minecraft")},
				// In-cluster only (mc-router never routes it): the console.
				{Name: "rcon", Port: rconPort, TargetPort: intstr.FromString("rcon")},
			},
		},
	}
}

// BuildStatefulSet is the server itself, created asleep (0 replicas): the
// first login through mc-router, or the Start button, wakes it.
func BuildStatefulSet(r *Request, o Options) *appsv1.StatefulSet {
	labels := selectorLabels(r.Name)
	zero := int32(0)
	grace := int64(120) // the image saves the world on SIGTERM
	fsGroup := int64(1000)

	mem := resource.MustParse(itoa(PodMemoryMi(r.MemoryGiB)) + "Mi")

	env := []corev1.EnvVar{
		{Name: "EULA", Value: "TRUE"},
		{Name: "TYPE", Value: string(r.Type)},
		{Name: "MEMORY", Value: itoa(r.MemoryGiB) + "G"},
		{Name: "MOTD", Value: r.Name},
		{Name: "ENABLE_RCON", Value: "true"},
		{Name: envRCONPass, Value: randomPassword()},
	}
	switch r.Type {
	case Modrinth:
		env = append(env, corev1.EnvVar{Name: "MODRINTH_MODPACK", Value: r.Modpack})
	case CurseForge:
		env = append(env, corev1.EnvVar{Name: "CF_PAGE_URL", Value: r.Modpack})
	default:
		env = append(env, corev1.EnvVar{Name: "VERSION", Value: r.Version})
	}
	if r.OpName != "" {
		env = append(env, corev1.EnvVar{Name: "OPS", Value: r.OpName})
	}
	if len(r.Mods) > 0 {
		env = append(env, corev1.EnvVar{Name: envMods, Value: strings.Join(r.Mods, ",")})
	}
	if len(r.Props) > 0 {
		env = append(env, corev1.EnvVar{Name: envProps, Value: strings.Join(r.Props, "\n")})
	}

	var envFrom []corev1.EnvFromSource
	if r.Type == CurseForge {
		optional := true
		envFrom = append(envFrom, corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: o.CFSecret},
			Optional:             &optional,
		}})
	}

	storageClass := o.StorageClass
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: r.Name, Labels: labels, Annotations: annotations(r)},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: r.Name,
			Replicas:    &zero,
			Selector:    &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: &grace,
					EnableServiceLinks:            ptr(false),
					SecurityContext:               &corev1.PodSecurityContext{FSGroup: &fsGroup},
					Containers: []corev1.Container{{
						Name:    containerName,
						Image:   r.Image(),
						Env:     env,
						EnvFrom: envFrom,
						Ports: []corev1.ContainerPort{
							{Name: "minecraft", ContainerPort: gamePort},
							{Name: "rcon", ContainerPort: rconPort},
						},
						Resources: corev1.ResourceRequirements{
							// No CPU limit: throttling makes startup and world generation crawl.
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: mem},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: mem},
						},
						// Ready only once the server answers a status ping, so
						// mc-router holds players until they can log in.
						ReadinessProbe: &corev1.Probe{
							ProbeHandler:        corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"mc-health"}}},
							InitialDelaySeconds: 20,
							PeriodSeconds:       5,
							FailureThreshold:    120,
						},
						VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
					}},
				},
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "data", Labels: labels},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					StorageClassName: &storageClass,
					Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: o.StorageSize}},
				},
			}},
		},
	}
}

// PodMemoryMi is the container memory for a heap of heapGiB: the JVM needs
// room beyond the heap (metaspace, code cache, threads, native buffers), and
// that grows with big modpacks: ATM10 on an 8 GiB heap was OOM-killed with
// 1.5 GiB extra. So: 30% of the heap, at least 1.5 GiB.
func PodMemoryMi(heapGiB int) int {
	heap := heapGiB * 1024
	return heap + max(1536, heap*3/10)
}

// PVCName is the world volume the StatefulSet's claim template creates.
func PVCName(name string) string { return "data-" + name + "-0" }

func podName(name string) string { return name + "-0" }

func randomPassword() string {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func ptr[T any](v T) *T { return &v }
