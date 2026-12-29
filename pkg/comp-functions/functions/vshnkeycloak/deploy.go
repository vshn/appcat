package vshnkeycloak

import (
	"context"
	"crypto/md5"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/template"
	"time"

	xkubev1 "github.com/vshn/appcat/v4/apis/kubernetes/v1alpha2"

	xfnproto "github.com/crossplane/function-sdk-go/proto/v1"
	prom "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	xhelmv1 "github.com/vshn/appcat/v4/apis/helm/release/v1beta1"
	vshnv1 "github.com/vshn/appcat/v4/apis/vshn/v1"
	"github.com/vshn/appcat/v4/pkg/common/utils"
	"github.com/vshn/appcat/v4/pkg/comp-functions/functions/common"
	"github.com/vshn/appcat/v4/pkg/comp-functions/functions/common/maintenance"
	"github.com/vshn/appcat/v4/pkg/comp-functions/functions/vshnpostgres"
	"github.com/vshn/appcat/v4/pkg/comp-functions/runtime"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

const (
	// Each instance has two admin accounts by default.
	// One that's exposed to the user and one that's kept internally.
	// The internal one is used for scripts within the keycloak image to handle various configurations.
	internalAdminPWSecretField    = "internalAdminPassword"
	adminPWSecretField            = "adminPassword"
	adminPWConnectionDetailsField = "KEYCLOAK_PASSWORD"
	adminConnectionDetailsField   = "KEYCLOAK_USERNAME"
	hostConnectionDetailsField    = "KEYCLOAK_HOST"
	urlConnectionDetailsField     = "KEYCLOAK_URL"
	serviceSuffix                 = "keycloakx-http"
	pullsecretName                = "pullsecret"
	defaultImageRepository        = "docker-registry.inventage.com:10121/keycloak-competence-center/keycloak-managed"
	providerInitName              = "copy-original-providers"
	dbcheckerInitName             = "dbchecker"
	pgCertsVolumeName             = "postgresql-certs"
	pgCertsMountPath              = "/certs/pg"
	realmInitName                 = "copy-original-realm-setup"
	customImagePullsecretName     = "customimagepullsecret"
	restoreCredentialsSuffix      = "restore-credentials"
	cdCertsSuffix                 = "-keycloakx-http-server-cert"
	customMountTypeSecret         = "secret"
	customMountTypeConfigMap      = "configMap"
	fullImagePullsecretName       = "fullimagepullsecret"
	dockerHubAuthKey              = "https://index.docker.io/v1/"
)

// splitImageRef splits a Docker image reference into repository and tag.
// It handles registries with ports (e.g. "registry:5000/repo:tag") by only treating
// a colon as a tag separator when it appears after the last slash.
// Digest references (repo@sha256:...) are not supported; use repo:tag form.
// If no tag is present, tag is returned as empty string.
func splitImageRef(ref string) (repo, tag string) {
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon > lastSlash {
		return ref[:lastColon], ref[lastColon+1:]
	}
	return ref, ""
}

//go:embed scripts/copy-kc-creds.sh
var keycloakCredentialsCopyJobScript string

//go:embed scripts/dbchecker.sh
var dbcheckerScript string

//go:embed templates/copy-custom-files.tmpl
var keycloakCustomFilesCopyCommandTemplate string

// Folders that may not be replaced by the custom files init container
// https://www.keycloak.org/server/directory-structure#_directory_structure
var keycloakRootFolders = []string{
	"providers",
	"themes",
	"lib",
	"conf",
	"bin",
}

func IsKeycloakRootFolder(folder string) bool {
	for _, rootFolder := range keycloakRootFolders {
		if strings.EqualFold(folder, rootFolder) {
			return true
		}
	}
	return false
}

// DeployKeycloak deploys a keycloak instance via the codecentric Helm Chart.
func DeployKeycloak(ctx context.Context, comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime) *xfnproto.Result {
	err := svc.GetObservedComposite(comp)
	if err != nil {
		return runtime.NewFatalResult(fmt.Errorf("cannot get composite: %w", err))
	}

	svc.Log.Info("Adding postgresql instance")

	pgBuncerConfig := map[string]string{
		"ignore_startup_parameters": "extra_float_digits, search_path",
	}

	pgSecret, err := common.NewPostgreSQLDependencyBuilder(svc, comp).
		AddParameters(comp.Spec.Parameters.Service.PostgreSQLParameters).
		AddPGBouncerConfig(pgBuncerConfig).
		AddRestore(comp.Spec.Parameters.Restore, comp.Kind).
		SetCustomMaintenanceSchedule(20 * time.Minute).
		CreateDependency()
	if err != nil {
		return runtime.NewWarningResult(fmt.Sprintf("cannot create postgresql instance: %s", err))
	}

	svc.Log.Info("Bootstrapping instance namespace and rbac rules")
	err = common.BootstrapInstanceNs(ctx, comp, comp.GetServiceName(), comp.GetName()+"-instanceNs", svc)
	if err != nil {
		return runtime.NewWarningResult(fmt.Sprintf("cannot bootstrap instance namespace: %s", err))
	}

	svc.Log.Info("Add pull secret")
	err = addPullSecret(comp, svc)
	if err != nil {
		return runtime.NewWarningResult(fmt.Sprintf("cannot deploy pull secret: %s", err))
	}

	obsRelease := &xhelmv1.Release{}
	err = svc.GetObservedComposedResource(obsRelease, comp.GetName()+"-release")
	if err == runtime.ErrNotFound {

		svc.Log.Info("Checking readiness of cluster")

		resourceCDMap := map[string][]string{
			comp.GetName() + common.PgInstanceNameSuffix: {
				vshnpostgres.PostgresqlHost,
				vshnpostgres.PostgresqlPort,
				vshnpostgres.PostgresqlDb,
				vshnpostgres.PostgresqlUser,
				vshnpostgres.PostgresqlPassword,
			},
		}

		ready, err := svc.WaitForObservedDependenciesWithConnectionDetails(comp.GetName(), resourceCDMap)
		if err != nil {
			// We're returning a fatal here, so in case something is wrong we won't delete anything by mistake.
			return runtime.NewFatalResult(err)
		} else if !ready {
			return runtime.NewWarningResult("postgresql instance not yet ready")
		}
	}

	svc.Log.Info("Adding release")

	var adminSecret string
	if comp.Spec.Parameters.Restore != nil {
		oldCreds, err := copyKeycloakCredentials(comp, svc)
		if err != nil {
			return runtime.NewWarningResult(fmt.Sprintf("cannot copy keycloak credentials: %s", err))
		}
		if oldCreds == nil {
			return runtime.NewWarningResult("waiting for restore credentials to be available")
		}
		adminSecret, err = common.AddCredentialsSecretFromValues(comp, svc, oldCreds, []string{internalAdminPWSecretField, adminPWSecretField}, common.DisallowDeletion)
		if err != nil {
			return runtime.NewWarningResult(fmt.Sprintf("cannot set restore admin secret: %s", err))
		}
	} else {
		adminSecret, err = common.AddCredentialsSecret(comp, svc, []string{internalAdminPWSecretField, adminPWSecretField}, common.DisallowDeletion)
		if err != nil {
			return runtime.NewWarningResult(fmt.Sprintf("cannot generate admin secret: %s", err))
		}
	}

	cd, err := svc.GetObservedComposedResourceConnectionDetails(adminSecret)
	if err != nil {
		return runtime.NewWarningResult(fmt.Sprintf("cannot get observed connection details for keycloak admin: %s", err))
	}

	svc.SetConnectionDetail(adminPWConnectionDetailsField, cd[adminPWSecretField])
	svc.SetConnectionDetail(adminConnectionDetailsField, []byte("admin"))
	svc.SetConnectionDetail(hostConnectionDetailsField, []byte(fmt.Sprintf("%s-%s.%s.svc.cluster.local", comp.GetName(), serviceSuffix, comp.GetInstanceNamespace())))

	if err := handleCustomConfig(ctx, comp, svc, adminSecret); err != nil {
		return runtime.NewWarningResult(fmt.Sprintf("cannot handle custom config: %s", err))
	}

	if err := handleCustomMounts(ctx, comp, svc); err != nil {
		return runtime.NewWarningResult(fmt.Sprintf("cannot handle custom mounts: %s", err))
	}

	err = addRelease(ctx, svc, comp, adminSecret, pgSecret)
	if err != nil {
		return runtime.NewWarningResult(fmt.Sprintf("cannot create release: %s", err))
	}

	svc.Log.Info("Creating Keycloak TLS certs")
	// The helm chart appends `-keycloakx-http` to the http service.
	_, err = common.CreateTLSCerts(ctx, comp.GetInstanceNamespace(), comp.GetName()+"-keycloakx-http", svc, nil)
	if err != nil {
		return runtime.NewWarningResult(fmt.Sprintf("cannot add tls certificate: %s", err))
	}

	cdObjectName := comp.GetName() + cdCertsSuffix

	err = svc.AddObservedConnectionDetails(cdObjectName)
	if err != nil {
		svc.Log.Error(err, "cannot set connection details")
		svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot set connection details: %s", err)))
	}

	err = addServiceMonitor(comp, svc)
	if err != nil {
		return runtime.NewWarningResult(fmt.Sprintf("cannot add service monitor: %s", err))
	}

	return nil
}

func handleCustomConfig(ctx context.Context, comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime, adminSecret string) error {
	l := svc.Log
	customConfigurationRef := comp.Spec.Parameters.Service.CustomConfigurationRef
	customEnvVariablesRef := comp.Spec.Parameters.Service.CustomEnvVariablesRef
	envFrom := comp.Spec.Parameters.Service.EnvFrom

	if customConfigurationRef == nil && customEnvVariablesRef == nil && envFrom == nil {
		return nil
	}

	configMapName := comp.GetName() + "-config-map"
	envSecretName := comp.GetName() + "-env-secret"

	var currentConfigHash, currentEnvHash string

	if customConfigurationRef != nil {
		cm := &corev1.ConfigMap{}
		obj, err := svc.CopyKubeResource(ctx, cm, configMapName, *customConfigurationRef, comp.GetClaimNamespace(), comp.GetInstanceNamespace())
		if err != nil {
			l.Error(err, "cannot copy ConfigMap")
			svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot copy ConfigMap: %s", err)))
			return nil
		}
		dataBytes, err := json.Marshal(obj.(*corev1.ConfigMap).Data)
		if err != nil {
			l.Error(err, "cannot marshal ConfigMap data for hashing")
			svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot marshal ConfigMap data for hashing: %s", err)))

			return nil
		}
		currentConfigHash = fmt.Sprintf("%x", md5.Sum(dataBytes))
	}

	if customEnvVariablesRef != nil {
		sec := &corev1.Secret{}
		obj, err := svc.CopyKubeResource(ctx, sec, envSecretName, *customEnvVariablesRef, comp.GetClaimNamespace(), comp.GetInstanceNamespace())
		if err != nil {
			l.Error(err, "cannot copy Secret")
			svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot copy Secret: %s", err)))
			return nil
		}
		dataBytes, err := json.Marshal(obj.(*corev1.Secret).Data)
		if err != nil {
			l.Error(err, "cannot marshal Secret data for hashing")
			svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot marshal Secret data for hashing: %s", err)))
			return nil
		}
		currentEnvHash = fmt.Sprintf("%x", md5.Sum(dataBytes))
	}

	if envFrom != nil {
		var envFromData []byte
		for _, ef := range *envFrom {
			if ef.SecretRef != nil {
				sec := &corev1.Secret{}
				obj, err := svc.CopyKubeResource(ctx, sec, comp.GetName()+"-env-secret-"+ef.SecretRef.Name, ef.SecretRef.Name, comp.GetClaimNamespace(), comp.GetInstanceNamespace())
				if err != nil {
					l.Error(err, "cannot copy envFrom Secret", "secretName", ef.SecretRef.Name)
					svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot copy envFrom Secret %q: %s", ef.SecretRef.Name, err)))
					continue
				}
				dataBytes, err := json.Marshal(obj.(*corev1.Secret).Data)
				if err != nil {
					l.Error(err, "cannot marshal Secret data for hashing", "secretName", ef.SecretRef.Name)
					continue
				}
				envFromData = append(envFromData, dataBytes...)
			}
			if ef.ConfigMapRef != nil {
				cm := &corev1.ConfigMap{}
				obj, err := svc.CopyKubeResource(ctx, cm, comp.GetName()+"-env-cm-"+ef.ConfigMapRef.Name, ef.ConfigMapRef.Name, comp.GetClaimNamespace(), comp.GetInstanceNamespace())
				if err != nil {
					l.Error(err, "cannot copy envFrom ConfigMap", "configMapName", ef.ConfigMapRef.Name)
					svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot copy envFrom ConfigMap %q: %s", ef.ConfigMapRef.Name, err)))
					continue
				}
				dataBytes, err := json.Marshal(obj.(*corev1.ConfigMap).Data)
				if err != nil {
					l.Error(err, "cannot marshal ConfigMap data for hashing", "configMapName", ef.ConfigMapRef.Name)
					continue
				}
				envFromData = append(envFromData, dataBytes...)
			}
		}
		if len(envFromData) > 0 {
			envFromHash := fmt.Sprintf("%x", md5.Sum(envFromData))
			if currentEnvHash != "" {
				currentEnvHash = fmt.Sprintf("%x", md5.Sum([]byte(currentEnvHash+envFromHash)))
			} else {
				currentEnvHash = envFromHash
			}
		}
	}

	lastConfigHash := comp.GetLastConfigHash()
	lastEnvHash := comp.GetLastEnvHash()

	if !configOrEnvChanged(currentConfigHash, lastConfigHash, currentEnvHash, lastEnvHash) {
		return nil
	}

	l.Info("Detected configuration change, managing job lifecycle")

	// Only create job if/once STS is healthy.
	err := addStsObserver(comp, svc)
	if err != nil {
		l.Error(err, "could not set up STS observer")
		svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("could not set up STS observer: %s", err)))
		return nil
	}

	stsObserved := appsv1.StatefulSet{}
	err = svc.GetObservedKubeObject(&stsObserved, comp.GetName()+"-sts-observer")
	if err != nil {
		l.Info("could not get STS observer, skipping config job", "error", err.Error())
		return nil
	}

	if stsObserved.Status.ReadyReplicas == 0 {
		l.Info("Observed STS is reporting 0 ready replicas, will not yet create config job")
		svc.SetDesiredResourceReadiness(comp.GetName()+"-sts-observer", runtime.ResourceUnReady)
		return nil
	}

	jobName := configApplyJobName(comp, currentConfigHash, currentEnvHash)

	observedJob := &batchv1.Job{}
	err = svc.GetObservedKubeObject(observedJob, jobName)
	if err != nil {
		l.Info("Job for new configuration not found. Creating it now", "jobName", jobName)
		applyJob := buildConfigApplyJob(comp, svc, adminSecret, jobName)
		if err := svc.SetDesiredKubeObject(applyJob, jobName, runtime.KubeOptionAllowDeletion); err != nil {
			l.Error(err, "cannot create config apply Job")
			svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot create config apply Job: %s", err)))
			return nil
		}
		svc.SetDesiredResourceReadiness(jobName, runtime.ResourceUnReady)
		return nil
	}

	if err := svc.SetDesiredKubeObject(observedJob, jobName, runtime.KubeOptionAllowDeletion); err != nil {
		l.Error(err, "cannot set desired kube object for existing job")
		svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot set desired kube object for existing job: %s", err)))
		return nil
	}

	if observedJob.Status.Succeeded > 0 {
		l.Info("Job has succeeded, updating composite status with new hashes", "jobName", jobName)
		comp.SetLastConfigHash(currentConfigHash)
		comp.SetLastEnvHash(currentEnvHash)

	} else if observedJob.Status.Failed > 0 {
		l.Error(fmt.Errorf("job has failed"), "The configuration job failed and requires manual intervention", "jobName", jobName)
		svc.SetDesiredResourceReadiness(jobName, runtime.ResourceUnReady)

	} else {
		l.Info("Job is still running, waiting for next reconciliation", "jobName", jobName)
		svc.SetDesiredResourceReadiness(jobName, runtime.ResourceUnReady)
	}

	return svc.SetDesiredCompositeStatus(comp)
}

func handleCustomMounts(ctx context.Context, comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime) error {
	l := svc.Log

	if len(comp.Spec.Parameters.Service.CustomMounts) > 0 {
		for _, m := range comp.Spec.Parameters.Service.CustomMounts {
			switch m.Type {
			case customMountTypeSecret:
				obj := &corev1.Secret{}
				_, err := svc.CopyKubeResource(ctx, obj, comp.GetName()+"-"+m.Name, m.Name, comp.GetClaimNamespace(), comp.GetInstanceNamespace())
				if err != nil {
					l.Error(err, "cannot copy Secret", "name", m.Name)
					svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot copy Secret %q: %s", m.Name, err)))
					return nil
				}
			case customMountTypeConfigMap:
				obj := &corev1.ConfigMap{}
				_, err := svc.CopyKubeResource(ctx, obj, comp.GetName()+"-"+m.Name, m.Name, comp.GetClaimNamespace(), comp.GetInstanceNamespace())
				if err != nil {
					l.Error(err, "cannot copy ConfigMap", "name", m.Name)
					svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("cannot copy ConfigMap %q: %s", m.Name, err)))
					return nil
				}
			default:
				err := fmt.Errorf("invalid customMount type %q for %q", m.Type, m.Name)
				l.Error(err, "invalid customMount", "name", m.Name, "type", m.Type)
				svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("invalid customMount type %q for %q", m.Type, m.Name)))
				return nil
			}
		}
	}
	return nil
}

func configOrEnvChanged(currentConfigHash, lastConfigHash, currentEnvHash, lastEnvHash string) bool {
	configChanged := currentConfigHash != "" && currentConfigHash != lastConfigHash
	envChanged := currentEnvHash != "" && currentEnvHash != lastEnvHash
	if !configChanged && !envChanged {
		return false
	}
	return true
}

func addStsObserver(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime) error {
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      comp.GetName() + "-keycloakx",
			Namespace: comp.GetInstanceNamespace(),
		},
	}
	return svc.SetDesiredKubeObject(sts, comp.GetName()+"-sts-observer", runtime.KubeOptionObserve, runtime.KubeOptionAllowDeletion)
}

// configApplyJobImageTag returns the image tag for the config apply job.
// It must match the tag the Keycloak release runs, so that the setup script
// in the job and the running server share the same version.
func configApplyJobImageTag(comp *vshnv1.VSHNKeycloak) string {
	if comp.Spec.Parameters.Service.CustomImage.Image != "" {
		return comp.Spec.Parameters.Service.Version
	}

	if tag := comp.Spec.Parameters.Maintenance.PinImageTag; tag != "" {
		return tag
	}

	if tag := comp.Status.CurrentReleaseTag; tag != "" {
		return tag
	}

	return comp.Spec.Parameters.Service.Version
}

// configApplyJobName returns the name of the config apply job. The image tag is
// part of the hash, so a version change runs the config against the new image.
func configApplyJobName(comp *vshnv1.VSHNKeycloak, configHash, envHash string) string {
	currentCombinedHash := fmt.Sprintf("%x", md5.Sum([]byte(configHash+envHash+configApplyJobImageTag(comp))))
	shortHash := currentCombinedHash[:8]
	jobName := fmt.Sprintf("%s-apply-cfg-%s", comp.GetName(), shortHash)

	if len(jobName) > 63 {
		maxLen := 63 - len(shortHash) - len("-apply-cfg-") - 1
		jobName = fmt.Sprintf("%s-apply-cfg-%s", comp.GetName()[:maxLen], shortHash)
	}

	return jobName
}

// keycloakImageRepository returns the repository for the Keycloak images.
// The component passes the repository as imageRegistry.
func keycloakImageRepository(svc *runtime.ServiceRuntime) string {
	if repository := svc.Config.Data["imageRegistry"]; repository != "" {
		return repository
	}

	return defaultImageRepository
}

// registryHostFromRepository returns the registry host of an image repository.
// Docker config auths maps use the host as key.
func registryHostFromRepository(repository string) string {
	host, _, _ := strings.Cut(repository, "/")
	if strings.ContainsAny(host, ".:") || host == "localhost" {
		return host
	}

	return dockerHubAuthKey
}

func buildConfigApplyJob(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime, adminSecret, jobName string) *batchv1.Job {
	volumes := []corev1.Volume{}
	if comp.Spec.Parameters.Service.CustomConfigurationRef != nil {
		volumes = append(volumes, corev1.Volume{
			Name: "keycloak-configs",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: *comp.Spec.Parameters.Service.CustomConfigurationRef,
					},
				},
			},
		})
	}

	envFrom := []corev1.EnvFromSource{}
	if comp.Spec.Parameters.Service.CustomEnvVariablesRef != nil {
		envFrom = append(envFrom, corev1.EnvFromSource{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: *comp.Spec.Parameters.Service.CustomEnvVariablesRef,
				},
			},
		})
	}

	if comp.Spec.Parameters.Service.EnvFrom != nil {
		envFrom = append(envFrom, *comp.Spec.Parameters.Service.EnvFrom...)
	}

	keycloakApiUrl := fmt.Sprintf("http://%s-%s.%s.svc.cluster.local", comp.GetName(), serviceSuffix, comp.GetInstanceNamespace())

	imageTag := configApplyJobImageTag(comp)

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: comp.GetInstanceNamespace(),
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To(int32(10)),
			TTLSecondsAfterFinished: ptr.To(int32(43200)),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy:    corev1.RestartPolicyOnFailure,
					ImagePullSecrets: []corev1.LocalObjectReference{{Name: pullsecretName}},
					Volumes:          volumes,
					Containers: []corev1.Container{
						{
							Name:            "apply-config",
							Image:           fmt.Sprintf("%s:%s", keycloakImageRepository(svc), imageTag),
							ImagePullPolicy: corev1.PullAlways,
							EnvFrom:         envFrom,
							Env: []corev1.EnvVar{
								{
									Name:  "KEYCLOAK_ADMIN",
									Value: "internaladmin",
								},
								{
									Name: "KEYCLOAK_ADMIN_PASSWORD",
									ValueFrom: &corev1.EnvVarSource{
										SecretKeyRef: &corev1.SecretKeySelector{
											LocalObjectReference: corev1.LocalObjectReference{
												Name: adminSecret,
											},
											Key: internalAdminPWSecretField,
										},
									},
								},
								{
									Name:  "KEYCLOAK_MANAGED",
									Value: "admin",
								},
								{
									Name: "KEYCLOAK_MANAGED_PASSWORD",
									ValueFrom: &corev1.EnvVarSource{
										SecretKeyRef: &corev1.SecretKeySelector{
											LocalObjectReference: corev1.LocalObjectReference{
												Name: adminSecret,
											},
											Key: adminPWSecretField,
										},
									},
								},
								{
									Name:  "KC_HTTP_RELATIVE_PATH",
									Value: comp.Spec.Parameters.Service.RelativePath,
								},
								{
									Name:  "KEYCLOAK_API_URL",
									Value: keycloakApiUrl,
								},
							},
							Command: []string{"sh", "-c", "/opt/keycloak/bin/keycloak-setup.sh"},
							VolumeMounts: func() []corev1.VolumeMount {
								mounts := []corev1.VolumeMount{}
								if comp.Spec.Parameters.Service.CustomConfigurationRef != nil {
									mounts = append(mounts, corev1.VolumeMount{
										Name:      "keycloak-configs",
										MountPath: "/opt/keycloak/setup/project",
									})
								}
								return mounts
							}(),
						},
					},
				},
			},
		},
	}
}

func addRelease(ctx context.Context, svc *runtime.ServiceRuntime, comp *vshnv1.VSHNKeycloak, adminSecret, pgSecret string) error {
	release, err := newRelease(ctx, svc, comp, adminSecret, pgSecret)
	if err != nil {
		return err
	}

	return svc.SetDesiredComposedResourceWithName(release, comp.GetName()+"-release")
}

func getResources(ctx context.Context, svc *runtime.ServiceRuntime, comp *vshnv1.VSHNKeycloak) (common.Resources, error) {
	l := svc.Log
	plan := comp.Spec.Parameters.Size.GetPlan(svc.Config.Data["defaultPlan"])

	resources, err := utils.FetchPlansFromConfig(ctx, svc, plan)
	if err != nil {
		err = fmt.Errorf("cannot fetch plans from the composition config, maybe they are not set: %w", err)
		return common.Resources{}, err
	}

	res, errs := common.GetResources(&comp.Spec.Parameters.Size, resources)
	if len(errs) != 0 {
		l.Error(errors.Join(errs...), "Cannot get Resources from plan and claim")
	}

	return res, nil
}

func newValues(ctx context.Context, svc *runtime.ServiceRuntime, comp *vshnv1.VSHNKeycloak, adminSecret, pgSecret string) (map[string]any, error) {
	values := map[string]any{}

	cd, err := svc.GetObservedComposedResourceConnectionDetails(comp.GetName() + common.PgInstanceNameSuffix)
	if err != nil {
		return nil, err
	}

	// The chart schema requires the port to be an integer or null.
	// Connection details might not be populated yet, so fall back to null.
	var dbPort any
	if rawPort := string(cd[vshnpostgres.PostgresqlPort]); rawPort != "" {
		port, err := strconv.Atoi(rawPort)
		if err != nil {
			return nil, fmt.Errorf("cannot parse PostgreSQL port %q from connection details: %w", rawPort, err)
		}
		dbPort = port
	}

	res, err := getResources(ctx, svc, comp)
	if err != nil {
		return nil, err
	}

	plan := comp.Spec.Parameters.Size.GetPlan(svc.Config.Data["defaultPlan"])
	nodeSelector, err := utils.FetchNodeSelectorFromConfig(ctx, svc, plan, comp.Spec.Parameters.Scheduling.NodeSelector)
	if err != nil {
		return values, fmt.Errorf("cannot fetch nodeSelector from the composition config: %w", err)
	}

	extraEnvMap := []map[string]any{
		{
			"name":  "KEYCLOAK_ADMIN",
			"value": "internaladmin",
		},
		{
			"name": "KEYCLOAK_ADMIN_PASSWORD",
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{
					"name": adminSecret,
					"key":  internalAdminPWSecretField,
				},
			},
		},
		{
			"name":  "KEYCLOAK_MANAGED",
			"value": "admin",
		},
		{
			"name": "KEYCLOAK_MANAGED_PASSWORD",
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{
					"name": adminSecret,
					"key":  adminPWSecretField,
				},
			},
		},
		{
			"name": "KC_DB_URL_PROPERTIES",
			// targetServerType=any is necessary only for stackgres based instances, remove once stackgres is gone
			"value": "?sslmode=verify-full&sslrootcert=/certs/pg/ca.crt&targetServerType=any",
		},
		{
			"name": "JAVA_OPTS_APPEND",
			"value": `-Djava.awt.headless=true
-Djgroups.dns.query={{ include "keycloak.fullname" . }}-headless`,
		},
		{
			"name":  "KC_HTTPS_CERTIFICATE_FILE",
			"value": "/certs/keycloak/tls.crt",
		},
		{
			"name":  "KC_HTTPS_CERTIFICATE_KEY_FILE",
			"value": "/certs/keycloak/tls.key",
		},
	}

	if adminFQDN := comp.Spec.Parameters.Service.AdminConsole.FQDN; adminFQDN != "" {
		extraEnvMap = append(
			extraEnvMap,
			map[string]any{
				"name":  "KC_HOSTNAME",
				"value": "https://" + comp.Spec.Parameters.Service.FQDN,
			},
			map[string]any{
				"name":  "KC_HOSTNAME_ADMIN",
				"value": "https://" + adminFQDN,
			},
		)
	}

	extraEnv, err := toYAML(extraEnvMap)
	if err != nil {
		return nil, err
	}

	// custom-providers and custom-themes are only needed for the runtime-copy approach
	// (old customizationImage path). A full custom image has providers/themes baked in;
	// mounting emptyDirs at those paths would shadow the image content.
	var extraVolumesMap []map[string]any
	if comp.Spec.Parameters.Service.CustomImage.Image == "" {
		extraVolumesMap = append(
			extraVolumesMap,
			map[string]any{"name": "custom-providers", "emptyDir": nil},
			map[string]any{"name": "custom-themes", "emptyDir": nil},
			map[string]any{"name": "custom-files", "emtpyDir": nil},
		)
	}
	extraVolumesMap = append(
		extraVolumesMap,
		map[string]any{"name": "keycloak-dist"},
		map[string]any{
			"name": pgCertsVolumeName,
			"secret": map[string]any{
				"secretName":  pgSecret,
				"defaultMode": 420,
			},
		},
		map[string]any{
			"name": "keycloak-certs",
			"secret": map[string]any{
				"secretName":  "tls-server-certificate",
				"defaultMode": 420,
			},
		},
	)

	for _, mount := range comp.Spec.Parameters.Service.CustomMounts {
		if mount.Type == customMountTypeSecret {
			extraVolumesMap = append(extraVolumesMap, map[string]any{
				"name": "custom-secret-" + mount.Name,
				"secret": map[string]any{
					"secretName":  mount.Name,
					"defaultMode": 420,
				},
			})
		} else if mount.Type == customMountTypeConfigMap {
			extraVolumesMap = append(extraVolumesMap, map[string]any{
				"name": "custom-configmap-" + mount.Name,
				"configMap": map[string]any{
					"name":        mount.Name,
					"defaultMode": 420,
				},
			})
		}
	}

	var extraVolumeMountsMap []map[string]any
	if comp.Spec.Parameters.Service.CustomImage.Image == "" {
		extraVolumeMountsMap = append(
			extraVolumeMountsMap,
			map[string]any{"name": "custom-providers", "mountPath": "/opt/keycloak/providers"},
			map[string]any{"name": "custom-themes", "mountPath": "/opt/keycloak/themes"},
		)
	}
	extraVolumeMountsMap = append(
		extraVolumeMountsMap,
		map[string]any{"name": pgCertsVolumeName, "mountPath": pgCertsMountPath},
		map[string]any{"name": "keycloak-certs", "mountPath": "/certs/keycloak"},
	)

	// Custom file volumes and mounts
	if len(comp.Spec.Parameters.Service.CustomFiles) > 0 {
		if comp.Spec.Parameters.Service.CustomizationImage.Image == "" {
			return nil, fmt.Errorf("custom files have been defined, but no customization image")
		}

		const extraVolumeName = "customization-image-files"
		extraVolumesMap = append(extraVolumesMap, map[string]any{
			"name":     extraVolumeName,
			"emptyDir": nil,
		})

		for _, file := range comp.Spec.Parameters.Service.CustomFiles {
			destination := strings.TrimPrefix(file.Destination, "/")
			if !isCustomFileDestinationValid(destination) {
				svc.Log.Error(nil, "Custom file destination seems bad, skipping", "destination", file.Destination)
				continue
			}

			extraVolumeMountsMap = append(extraVolumeMountsMap, map[string]any{
				"name":      extraVolumeName,
				"mountPath": "/opt/keycloak/" + destination,
				"subPath":   destination,
			})
		}
	}

	for _, mount := range comp.Spec.Parameters.Service.CustomMounts {
		if mount.Type == customMountTypeSecret {
			extraVolumeMountsMap = append(extraVolumeMountsMap, map[string]any{
				"name":      "custom-secret-" + mount.Name,
				"mountPath": "/custom/secrets/" + mount.Name,
				"readOnly":  true,
			})
		} else if mount.Type == customMountTypeConfigMap {
			extraVolumeMountsMap = append(extraVolumeMountsMap, map[string]any{
				"name":      "custom-configmap-" + mount.Name,
				"mountPath": "/custom/configs/" + mount.Name,
				"readOnly":  true,
			})
		}
	}

	extraVolumes, err := toYAML(extraVolumesMap)
	if err != nil {
		return nil, err
	}
	extraVolumeMounts, err := toYAML(extraVolumeMountsMap)
	if err != nil {
		return nil, err
	}

	probeBasePath := strings.TrimSuffix(comp.Spec.Parameters.Service.RelativePath, "/")

	values = map[string]any{
		"replicas":          comp.Spec.Parameters.Instances,
		"extraEnv":          extraEnv,
		"extraVolumes":      extraVolumes,
		"extraVolumeMounts": extraVolumeMounts,

		"command": buildKeycloakCommand(comp, svc),
		"database": map[string]any{
			"hostname": string(cd[vshnpostgres.PostgresqlHost]),
			"port":     dbPort,
			"database": string(cd[vshnpostgres.PostgresqlDb]),
			"username": string(cd[vshnpostgres.PostgresqlUser]),
			"password": string(cd[vshnpostgres.PostgresqlPassword]),
		},
		"metrics": map[string]any{
			"enabled": true,
		},
		"extraServiceMonitor": map[string]any{
			"enabled": true,
		},
		"serviceMonitor": map[string]any{
			"enabled": true,
		},
		"resources": map[string]any{
			"requests": map[string]any{
				"memory": res.ReqMem.String(),
				"cpu":    res.ReqCPU.String(),
			},
			"limits": map[string]any{
				"memory": res.Mem.String(),
				"cpu":    res.CPU.String(),
			},
		},
		"nodeSelector": nodeSelector,
		"dbchecker": map[string]any{
			"enabled": false,
		},
		// See https://github.com/keycloak/keycloak/issues/11286
		// readOnlyRootFilesystem: true
		"securityContext": map[string]any{
			"runAsUser":                nil,
			"allowPrivilegeEscalation": false,
			"capabilities": map[string]any{
				"drop": []string{
					"ALL",
				},
			},
		},
		// Workaround until https://github.com/codecentric/helm-charts/pull/784 is merged
		// Health endpoints are served under KC_HTTP_RELATIVE_PATH, so probes must include it.
		"livenessProbe":  fmt.Sprintf("{\"httpGet\": {\"path\": \"%s/health/live\", \"port\": \"http-internal\", \"scheme\": \"HTTPS\"}, \"initialDelaySeconds\": 0, \"timeoutSeconds\": 5}", probeBasePath),
		"readinessProbe": fmt.Sprintf("{\"httpGet\": {\"path\": \"%s/health/ready\", \"port\": \"http-internal\", \"scheme\": \"HTTPS\"}, \"initialDelaySeconds\": 10, \"timeoutSeconds\": 1}", probeBasePath),
		"startupProbe":   fmt.Sprintf("{\"httpGet\": {\"path\": \"%s/health\", \"port\": \"http-internal\", \"scheme\": \"HTTPS\"}, \"initialDelaySeconds\": 15, \"timeoutSeconds\": 1, \"failureThreshold\": 60, \"periodSeconds\": 5}", probeBasePath),
		"http": map[string]any{
			"relativePath": comp.Spec.Parameters.Service.RelativePath,
		},
		"podSecurityContext": nil,
	}

	var envFromMap []v1.EnvFromSource
	if comp.Spec.Parameters.Service.EnvFrom != nil {
		envFromMap = *comp.Spec.Parameters.Service.EnvFrom
	}

	// Deprecated field, the logic below is kept for backwards compatibility
	if comp.Spec.Parameters.Service.CustomEnvVariablesRef != nil {
		envFromMap = append(envFromMap, v1.EnvFromSource{
			SecretRef: &v1.SecretEnvSource{
				LocalObjectReference: v1.LocalObjectReference{
					Name: *comp.Spec.Parameters.Service.CustomEnvVariablesRef,
				},
			},
		})
	}

	if envFromMap != nil {
		envFrom, err := toYAML(envFromMap)
		if err != nil {
			return nil, err
		}

		values["extraEnvFrom"] = envFrom
	}

	if comp.Spec.Parameters.Service.CustomImage.Image != "" {
		repo, tag := splitImageRef(comp.Spec.Parameters.Service.CustomImage.Image)
		imageVal := map[string]interface{}{"repository": repo}
		if tag != "" {
			imageVal["tag"] = tag
		}
		values["image"] = imageVal
	} else if svc.Config.Data["imageRegistry"] != "" {
		values["image"] = map[string]interface{}{
			"repository": svc.Config.Data["imageRegistry"],
		}
	}

	return values, nil
}

func newRelease(ctx context.Context, svc *runtime.ServiceRuntime, comp *vshnv1.VSHNKeycloak, adminSecret, pgSecret string) (*xhelmv1.Release, error) {
	values, err := newValues(ctx, svc, comp, adminSecret, pgSecret)
	if err != nil {
		return nil, err
	}

	var releaseTag string
	if comp.Spec.Parameters.Service.CustomImage.Image != "" {
		// Custom image: version is embedded in the image reference.
		// Skip SetReleaseVersion to prevent it from overwriting values["image"]["tag"]
		// with the Keycloak service version.
		_, releaseTag = splitImageRef(comp.Spec.Parameters.Service.CustomImage.Image)
		if releaseTag != "" {
			comp.Status.CurrentReleaseTag = releaseTag
			maintenance.UpdatePinImageTagStatus(comp.Spec.Parameters.Maintenance.PinImageTag, &comp.Status.PinImageTagStatus)
			if err := svc.SetDesiredCompositeStatus(comp); err != nil {
				svc.Log.Error(err, "cannot update CurrentReleaseTag in status")
			}
		}
	} else {
		observedValues, err := common.GetObservedReleaseValues(svc, comp.GetName()+"-release")
		if err != nil {
			return nil, fmt.Errorf("cannot get observed release values: %w", err)
		}

		releaseTag, err = maintenance.SetReleaseVersion(ctx, comp.Spec.Parameters.Service.Version, values, observedValues, []string{"image", "tag"}, comp.Spec.Parameters.Maintenance.PinImageTag)
		if err != nil {
			return nil, fmt.Errorf("cannot set keycloak version for release: %w", err)
		}

		if releaseTag != "" {
			comp.Status.CurrentReleaseTag = releaseTag
			maintenance.UpdatePinImageTagStatus(comp.Spec.Parameters.Maintenance.PinImageTag, &comp.Status.PinImageTagStatus)
			if err := svc.SetDesiredCompositeStatus(comp); err != nil {
				svc.Log.Error(err, "cannot update CurrentReleaseTag in status")
			}
		}
	}

	err = addInitContainer(comp, svc, values, releaseTag, pgSecret)
	if err != nil {
		return nil, err
	}

	err = addServiceAccount(comp, svc, values)
	if err != nil {
		return nil, err
	}

	release, err := common.NewRelease(ctx, svc, comp, values, comp.GetName()+"-release")

	release.Spec.ForProvider.Chart.Name = "keycloakx"

	return release, err
}

// Checks if a customFile.destination is not within keycloak root folder or does path traversal
func isCustomFileDestinationValid(destination string) bool {
	d := strings.TrimPrefix(destination, "./")
	d = strings.TrimPrefix(d, "/")
	return !IsKeycloakRootFolder(d) && !strings.Contains(d, "..")
}

func toYAML(obj any) (string, error) {
	yamlBytes, err := yaml.Marshal(obj)
	return string(yamlBytes), err
}

// copyImagePullSecret copies a Docker registry secret from the claim namespace into the
// instance namespace so the Keycloak pod can pull its image. Both the full custom image
// and the deprecated customizationImage paths use this helper.
func copyImagePullSecret(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime, destSecretName, composedObjectName, sourceSecretName string) error {
	secretInstance := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      destSecretName,
			Namespace: comp.GetInstanceNamespace(),
		},
		Type: corev1.SecretTypeDockerConfigJson,
	}
	secretClaimRef := xkubev1.Reference{
		PatchesFrom: &xkubev1.PatchesFrom{
			DependsOn: xkubev1.DependsOn{
				APIVersion: "v1",
				Kind:       "Secret",
				Namespace:  comp.GetClaimNamespace(),
				Name:       sourceSecretName,
			},
			FieldPath: ptr.To("data"),
		},
		ToFieldPath: ptr.To("data"),
	}
	return svc.SetDesiredKubeObject(secretInstance, composedObjectName, runtime.KubeOptionAddRefs(secretClaimRef), runtime.KubeOptionAllowDeletion)
}

func copyFullImagePullSecret(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime) error {
	return copyImagePullSecret(
		comp, svc,
		fullImagePullsecretName,
		comp.GetName()+"-full-image-pull-secret",
		comp.Spec.Parameters.Service.CustomImage.ImagePullSecretRef.Name,
	)
}

func copyCustomImagePullSecret(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime) error {
	return copyImagePullSecret(
		comp, svc,
		customImagePullsecretName,
		comp.GetName()+"-custom-image-pull-secret",
		comp.Spec.Parameters.Service.CustomizationImage.ImagePullSecretRef.Name,
	)
}

func addPullSecret(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime) error {
	username := svc.Config.Data["registry_username"]
	password := svc.Config.Data["registry_password"]
	auth := fmt.Sprintf("%s:%s", username, password)

	authEncoded := base64.StdEncoding.EncodeToString([]byte(auth))

	secretMap := map[string]any{
		"auths": map[string]any{
			registryHostFromRepository(keycloakImageRepository(svc)): map[string]any{
				"username": username,
				"password": password,
				"auth":     authEncoded,
			},
		},
	}

	secretJSON, err := json.Marshal(secretMap)
	if err != nil {
		return err
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pullsecretName,
			Namespace: comp.GetInstanceNamespace(),
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			".dockerconfigjson": secretJSON,
		},
	}

	return svc.SetDesiredKubeObject(secret, comp.GetName()+"-pull-secret")
}

func addServiceAccount(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime, values map[string]any) error {
	pullSecrets := []map[string]any{
		{
			"name": pullsecretName,
		},
	}

	if comp.Spec.Parameters.Service.CustomImage.ImagePullSecretRef.Name != "" {
		if err := copyFullImagePullSecret(comp, svc); err != nil {
			return err
		}
		pullSecrets = append(pullSecrets, map[string]any{"name": fullImagePullsecretName})
	}

	if comp.Spec.Parameters.Service.CustomizationImage.ImagePullSecretRef.Name != "" {
		err := copyCustomImagePullSecret(comp, svc)
		if err != nil {
			return err
		}
		pullSecrets = append(pullSecrets, map[string]any{"name": customImagePullsecretName})
	}

	values["serviceAccount"] = map[string]any{
		"automountServiceAccountToken": false,
		"imagePullSecrets":             pullSecrets,
	}

	return nil
}

// buildKeycloakCommand builds the Keycloak startup command.
// --optimized is added for both the default Inventage image and full custom images built
// from the template (both run kc.sh build and produce optimized images).
// It is intentionally omitted for the deprecated customizationImage path, which copies
// JARs at runtime and is incompatible with --optimized.
// The flag is gated behind keycloak_images_optimized="true" in the composition config so
// it can be rolled out to lab/prod after Edwin confirms the managed images are optimized builds.
func buildKeycloakCommand(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime) []string {
	cmd := []string{
		"/opt/keycloak/bin/kc-with-setup.sh",
		"--verbose",
		"start",
		"--http-enabled=true",
		"--http-port=8080",
		"--hostname-strict=false",
		"--spi-events-listener-jboss-logging-success-level=info",
		"--spi-events-listener-jboss-logging-error-level=warn",
	}
	wantOptimized := comp.Spec.Parameters.Service.CustomizationImage.Image == "" && svc.Config.Data["keycloak_images_optimized"] == "true"

	if wantOptimized {
		// http-relative-path is a Keycloak build-time option. With --optimized, Keycloak uses the
		// image's pre-baked build (relative-path "/") and skips the startup build, so a non-root
		// relativePath would be silently ignored and Keycloak crash-loops (the setup waits for the
		// health endpoint under the new path, which is never served). Fall back to a runtime build
		// (plain start) for non-root relativePath, which rebuilds and honours the value.
		if strings.TrimSuffix(comp.Spec.Parameters.Service.RelativePath, "/") == "" {
			cmd = append(cmd, "--optimized")
		} else {
			svc.Log.Info("Disabling --optimized: a non-root service.relativePath requires a runtime Keycloak build", "relativePath", comp.Spec.Parameters.Service.RelativePath)
			svc.AddResult(runtime.NewWarningResult(
				"keycloak: --optimized disabled because service.relativePath is not '/'; falling back to a " +
					"runtime build (slower startup). http-relative-path is a build-time option and is " +
					"incompatible with optimized prebuilt images.",
			))
		}
	}
	return cmd
}

func addInitContainer(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime, values map[string]any, version, pgSecret string) error {
	dbchecker, err := buildDBCheckerInitContainer(svc, values, pgSecret)
	if err != nil {
		return err
	}

	if comp.Spec.Parameters.Service.CustomImage.Image != "" {
		// Full custom image: providers/themes are baked in by kc.sh build.
		// Only dbchecker init container needed.
		extraInitContainers, err := toYAML([]map[string]any{dbchecker})
		if err != nil {
			return err
		}
		values["extraInitContainers"] = extraInitContainers
		return nil
	}

	extraInitContainersMap := []map[string]any{
		dbchecker,
		{
			"name":            providerInitName,
			"image":           fmt.Sprintf("%s:%s", keycloakImageRepository(svc), version),
			"imagePullPolicy": "IfNotPresent",
			"command": []string{
				"sh",
			},
			"args": []string{
				"-c",
				`echo "Copying original provider files..."
cp -R /opt/keycloak/providers/*.jar /custom-providers
ls -lh /custom-providers`,
			},
			"volumeMounts": []map[string]any{
				{
					"name":      "custom-providers",
					"mountPath": "/custom-providers",
				},
			},
		},
	}
	extraInitContainersMap, err = addCustomInitContainer(comp, extraInitContainersMap)
	if err != nil {
		return err
	}

	extraInitContainersMap, err = addCustomFileCopyInitContainer(comp, extraInitContainersMap)
	if err != nil {
		return fmt.Errorf("cannot add custom file copy init container: %w", err)
	}

	extraInitContainers, err := toYAML(extraInitContainersMap)
	if err != nil {
		return err
	}

	values["extraInitContainers"] = extraInitContainers

	return nil
}

func buildDBCheckerInitContainer(svc *runtime.ServiceRuntime, values map[string]any, pgSecret string) (map[string]any, error) {
	db, ok := values["database"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("database values not set in helm values")
	}

	image := svc.Config.Data["postgres_client_image"]
	if image == "" {
		return nil, fmt.Errorf("postgres_client_image not configured")
	}

	pgPort := ""
	if port, ok := db["port"].(int); ok {
		pgPort = strconv.Itoa(port)
	}

	return map[string]any{
		"name":            dbcheckerInitName,
		"image":           image,
		"imagePullPolicy": "IfNotPresent",
		"command":         []string{"sh", "-c", dbcheckerScript},
		"env": []map[string]any{
			{"name": "PGHOST", "value": db["hostname"]},
			{"name": "PGPORT", "value": pgPort},
			{"name": "PGUSER", "value": db["username"]},
			{"name": "PGDATABASE", "value": db["database"]},
			// Must match Keycloak's KC_DB_URL_PROPERTIES, otherwise the check
			// validates a connection path Keycloak never uses.
			{"name": "PGSSLMODE", "value": "verify-full"},
			{"name": "PGSSLROOTCERT", "value": pgCertsMountPath + "/ca.crt"},
			{"name": "PGCONNECT_TIMEOUT", "value": "5"},
			{"name": "PGPASSWORD", "valueFrom": map[string]any{
				"secretKeyRef": map[string]any{
					"name": pgSecret,
					"key":  vshnpostgres.PostgresqlPassword,
				},
			}},
		},
		"volumeMounts": []map[string]any{
			{"name": pgCertsVolumeName, "mountPath": pgCertsMountPath},
		},
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"capabilities": map[string]any{
				"drop": []string{"ALL"},
			},
		},
	}, nil
}

func addCustomInitContainer(comp *vshnv1.VSHNKeycloak, extraInitContainersMap []map[string]any) ([]map[string]any, error) {
	if comp.Spec.Parameters.Service.CustomizationImage.Image != "" {

		extraInitContainersThemeProvidersMap := map[string]any{
			"name":            "copy-custom-themes-providers",
			"image":           comp.Spec.Parameters.Service.CustomizationImage.Image,
			"imagePullPolicy": "Always",
			"command": []string{
				"sh",
			},
			"args": []string{
				"-c",
				`echo "Copying custom themes..."
cp -Rv /themes/*  /custom-themes
echo "Copying custom providers..."
cp -Rv /providers/* /custom-providers
exit 0`,
			},
			"volumeMounts": []map[string]any{
				{
					"name":      "custom-providers",
					"mountPath": "/custom-providers",
				},
				{
					"name":      "custom-themes",
					"mountPath": "/custom-themes",
				},
			},
		}
		extraInitContainersMap = append(extraInitContainersMap, extraInitContainersThemeProvidersMap)
	}
	return extraInitContainersMap, nil
}

func addCustomFileCopyInitContainer(comp *vshnv1.VSHNKeycloak, extraInitContainersMap []map[string]any) ([]map[string]any, error) {
	if len(comp.Spec.Parameters.Service.CustomFiles) < 1 {
		return extraInitContainersMap, nil
	}

	files := []map[string]string{}
	for _, customFile := range comp.Spec.Parameters.Service.CustomFiles {
		finalDestination := strings.TrimPrefix(customFile.Destination, "./")
		finalDestination = strings.TrimPrefix(finalDestination, "/")
		if !isCustomFileDestinationValid(finalDestination) {
			return nil, fmt.Errorf("destination '%s' is bad", finalDestination)
		}

		files = append(files, map[string]string{
			"source":      strings.TrimPrefix(customFile.Source, "/"),
			"destination": finalDestination,
		})
	}

	var copyCommand strings.Builder
	t, err := template.New("tmpl").Funcs(map[string]any{"contains": strings.Contains}).Parse(keycloakCustomFilesCopyCommandTemplate)
	if err != nil {
		return nil, fmt.Errorf("failed to parse template: %w", err)
	}
	err = t.Execute(&copyCommand, files)
	if err != nil {
		return nil, fmt.Errorf("failed to execute template: %w", err)
	}

	extraInitContainerCustomFileCopyMap := map[string]any{
		"name":            "copy-custom-files",
		"image":           comp.Spec.Parameters.Service.CustomizationImage.Image,
		"imagePullPolicy": "Always",
		"command": []string{
			"sh",
		},
		"args": []string{
			"-c",
			copyCommand.String(),
		},
		"volumeMounts": []map[string]string{{
			"name":      "customization-image-files",
			"mountPath": "/custom",
		}},
	}
	extraInitContainersMap = append(extraInitContainersMap, extraInitContainerCustomFileCopyMap)

	return extraInitContainersMap, nil
}

// copyKeycloakCredentials schedules a Job to copy old credentials into a staging secret
// and creates an observe-only KubeObject for it. Returns the credential data once the
// copy job has run, or nil if the staging secret is not yet available.
func copyKeycloakCredentials(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime) (map[string][]byte, error) {
	copyJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      comp.GetName() + "-copyjob",
			Namespace: svc.Config.Data["controlNamespace"],
		},
		Spec: batchv1.JobSpec{
			Template: v1.PodTemplateSpec{
				Spec: v1.PodSpec{
					RestartPolicy:      "Never",
					ServiceAccountName: "copyserviceaccount",
					Containers: []v1.Container{
						{
							Name:    "copyjob",
							Image:   svc.Config.Data["kubectl_image"],
							Command: []string{"sh", "-c"},
							Args:    []string{common.RestoreScript(keycloakCredentialsCopyJobScript)},
							Env: []v1.EnvVar{
								{
									Name:  "CLAIM_NAMESPACE",
									Value: comp.GetClaimNamespace(),
								},
								{
									Name:  "CLAIM_NAME",
									Value: comp.Spec.Parameters.Restore.ClaimName,
								},
								{
									Name:  "TARGET_NAMESPACE",
									Value: comp.GetInstanceNamespace(),
								},
								{
									Name:  "TARGET_CLAIM",
									Value: comp.GetClaimName(),
								},
							},
						},
					},
				},
			},
		},
	}

	common.KeepObservedJobArgs(svc, copyJob, "copy-job")

	err := svc.SetDesiredKubeObjectWithName(copyJob, comp.GetName()+"-copyjob", "copy-job")
	if err != nil {
		return nil, fmt.Errorf("cannot create copyJob: %w", err)
	}

	// Observe-only KubeObject for the staging secret written by the copy job.
	// KubeOptionObserve prevents provider-kubernetes from managing (and overwriting) it.
	stagingSecretName := runtime.EscapeDNS1123(comp.GetName()+"-"+restoreCredentialsSuffix, false)
	stagingSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      stagingSecretName,
			Namespace: comp.GetInstanceNamespace(),
		},
	}
	err = svc.SetDesiredKubeObject(stagingSecret, stagingSecretName, runtime.KubeOptionObserve)
	if err != nil {
		return nil, fmt.Errorf("cannot create restore credentials observer: %w", err)
	}

	// Returns nil until the copy job has run and the secret exists.
	observed := &corev1.Secret{}
	err = svc.GetObservedKubeObject(observed, stagingSecretName)
	if err != nil {
		if errors.Is(err, runtime.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot observe restore credentials: %w", err)
	}

	if len(observed.Data) == 0 {
		return nil, nil
	}

	return observed.Data, nil
}

func addServiceMonitor(comp *vshnv1.VSHNKeycloak, svc *runtime.ServiceRuntime) error {
	basePath := strings.TrimSuffix(comp.Spec.Parameters.Service.RelativePath, "/")

	serviceMonitor := prom.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      comp.GetName() + "-service-monitor",
			Namespace: comp.GetInstanceNamespace(),
		},
		Spec: prom.ServiceMonitorSpec{
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app.kubernetes.io/component": "http",
					"app.kubernetes.io/instance":  comp.GetName(),
					"app.kubernetes.io/name":      "keycloakx",
				},
			},
			Endpoints: []prom.Endpoint{
				{
					Port:     "http-internal",
					Path:     basePath + "/metrics",
					Interval: "15s",
					Scheme:   "https",
					TLSConfig: &prom.TLSConfig{
						SafeTLSConfig: prom.SafeTLSConfig{
							InsecureSkipVerify: true,
						},
					},
				},
				{
					Port:     "http",
					Path:     basePath + "/realms/master/metrics",
					Interval: "15s",
					Scheme:   "http",
				},
			},
		},
	}
	return svc.SetDesiredKubeObject(&serviceMonitor, comp.GetName()+"-service-monitor")
}
