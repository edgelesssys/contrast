// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package kuberesource

import (
	"fmt"

	"github.com/edgelesssys/contrast/internal/platforms"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	applyappsv1 "k8s.io/client-go/applyconfigurations/apps/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	applyschedulingv1 "k8s.io/client-go/applyconfigurations/scheduling/v1"
)

// CoordinatorBundle returns the Coordinator and a matching Service.
func CoordinatorBundle() []any {
	coordinator := Coordinator("")

	coordinatorService := ServiceForStatefulSet(coordinator.StatefulSetApplyConfiguration).
		WithAnnotations(map[string]string{ExposeServiceAnnotationKey: "true"})
	coordinatorService.Spec.WithPublishNotReadyAddresses(true)

	coordinatorReadyService := ServiceForStatefulSet(coordinator.StatefulSetApplyConfiguration).
		WithName(*coordinatorService.GetName() + "-ready")

	return []any{
		coordinator.StatefulSetApplyConfiguration,
		coordinator.ServiceAccountApplyConfiguration,
		coordinator.RoleApplyConfiguration,
		coordinator.RoleBindingApplyConfiguration,
		coordinatorService,
		coordinatorReadyService,
	}
}

// Runtime returns a set of resources for registering and installing the runtime.
func Runtime(platform platforms.Platform) ([]any, error) {
	ns := ""

	runtimeClass, err := ContrastRuntimeClass(platform)
	if err != nil {
		return nil, fmt.Errorf("creating runtime class: %w", err)
	}

	runtimeClassApplyConfig := runtimeClass.RuntimeClassApplyConfiguration
	nodeInstaller, err := NodeInstaller(ns, platform)
	if err != nil {
		return nil, fmt.Errorf("creating node installer: %w", err)
	}

	return []any{
		runtimeClassApplyConfig,
		nodeInstaller,
	}, nil
}

// LogCollector returns the DaemonSet and PriorityClass that deploy the
// k8s-log-collector image. This is dev/test-only infrastructure consumed by
// the get-logs script.
func LogCollector() []any {
	const (
		name              = "log-collector"
		component         = "test-resources"
		priorityClassName = "high-priority-logcollector"
	)

	labels := WorkloadLabels(name, component)

	tolerations := []*applycorev1.TolerationApplyConfiguration{
		applycorev1.Toleration().
			WithKey("node-role.kubernetes.io/control-plane").
			WithOperator(corev1.TolerationOpExists).
			WithEffect(corev1.TaintEffectNoSchedule),
		applycorev1.Toleration().
			WithKey("node-role.kubernetes.io/master").
			WithOperator(corev1.TolerationOpExists).
			WithEffect(corev1.TaintEffectNoSchedule),
	}

	ds := DaemonSet(name, "").
		WithLabels(WorkloadLabels(name, component)).
		WithSpec(
			DaemonSetSpec().
				WithSelector(LabelSelector().WithMatchLabels(labels)).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(labels).
						WithSpec(
							PodSpec().
								WithPriorityClassName(priorityClassName).
								WithTolerations(tolerations...).
								WithContainers(
									Container().
										WithName(name).
										WithImage("ghcr.io/edgelesssys/contrast/k8s-log-collector:latest").
										WithVolumeMounts(
											VolumeMount().WithName("log-volume").WithMountPath("/logs").WithReadOnly(true),
											VolumeMount().WithName("journal-volume").WithMountPath("/journal").WithReadOnly(true),
											VolumeMount().WithName("containerd-run").WithMountPath("/run/containerd").WithReadOnly(true),
											VolumeMount().WithName("k3s-containerd-run").WithMountPath("/run/k3s/containerd").WithReadOnly(true),
											VolumeMount().WithName("k3s-containerd-root").WithMountPath("/var/lib/rancher/k3s/agent/containerd").WithReadOnly(true),
										).
										WithEnv(
											EnvVar().WithName("POD_NAMESPACE").
												WithValueFrom(
													applycorev1.EnvVarSource().
														WithFieldRef(applycorev1.ObjectFieldSelector().WithFieldPath("metadata.namespace")),
												),
											EnvVar().WithName("NODE_NAME").
												WithValueFrom(
													applycorev1.EnvVarSource().
														WithFieldRef(applycorev1.ObjectFieldSelector().WithFieldPath("spec.nodeName")),
												),
										),
								).
								WithVolumes(
									Volume().WithName("log-volume").
										WithHostPath(HostPathVolumeSource().WithPath("/var/log/pods").WithType(corev1.HostPathDirectory)),
									Volume().WithName("journal-volume").
										WithHostPath(HostPathVolumeSource().WithPath("/var/log/journal").WithType(corev1.HostPathDirectoryOrCreate)),
									Volume().WithName("containerd-run").
										WithHostPath(HostPathVolumeSource().WithPath("/run/containerd").WithType(corev1.HostPathDirectoryOrCreate)),
									Volume().WithName("k3s-containerd-run").
										WithHostPath(HostPathVolumeSource().WithPath("/run/k3s/containerd").WithType(corev1.HostPathDirectoryOrCreate)),
									Volume().WithName("k3s-containerd-root").
										WithHostPath(HostPathVolumeSource().WithPath("/var/lib/rancher/k3s/agent/containerd").WithType(corev1.HostPathDirectoryOrCreate)),
								),
						),
				),
		)

	pc := applyschedulingv1.PriorityClass(priorityClassName).
		WithValue(10000000).
		WithGlobalDefault(false).
		WithDescription("This priority class is used to prioritize the log collector pod creation before anything else")

	return []any{ds, pc}
}

// OpenSSL returns a set of resources for testing with OpenSSL.
func OpenSSL() []any {
	const (
		backendName  = "openssl-backend"
		frontendName = "openssl-frontend"
		component    = "openssl"
	)
	ns := ""
	backend := Deployment(backendName, ns).
		WithLabels(WorkloadLabels(backendName, component)).
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(
					LabelSelector().
						WithMatchLabels(WorkloadLabels(backendName, component)),
				).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(backendName, component)).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("openssl-backend").
										WithImage("ghcr.io/edgelesssys/contrast/openssl:latest").
										WithCommand("/bin/sh", "-c", "openssl s_server -port 443 -Verify 2 -verify_return_error -CAfile /contrast/tls-config/mesh-ca.pem -cert /contrast/tls-config/certChain.pem -key /contrast/tls-config/key.pem").
										WithPorts(
											ContainerPort().
												WithName("https").
												WithContainerPort(443),
										).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(250),
										).
										WithReadinessProbe(
											Probe().
												WithInitialDelaySeconds(1).
												WithPeriodSeconds(5).
												WithTCPSocket(TCPSocketAction().
													WithPort(intstr.FromInt(443))),
										),
								),
						),
				),
		)

	backendService := ServiceForDeployment(backend)

	frontend := Deployment(frontendName, ns).
		WithLabels(WorkloadLabels(frontendName, component)).
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(
					LabelSelector().
						WithMatchLabels(WorkloadLabels(frontendName, component)),
				).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(frontendName, component)).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("openssl-frontend").
										WithImage("ghcr.io/edgelesssys/contrast/openssl:latest").
										WithCommand("/bin/sh", "-c", "openssl s_server -www -port 443 -cert /contrast/tls-config/certChain.pem -key /contrast/tls-config/key.pem -cert_chain /contrast/tls-config/certChain.pem").
										WithPorts(
											ContainerPort().
												WithName("https").
												WithContainerPort(443),
										).
										WithReadinessProbe(
											Probe().
												WithInitialDelaySeconds(1).
												WithPeriodSeconds(5).
												WithTCPSocket(TCPSocketAction().
													WithPort(intstr.FromInt(443))),
										).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(250),
										),
								),
						),
				),
		)

	frontendService := ServiceForDeployment(frontend)

	resources := []any{
		backend,
		backendService,
		frontend,
		frontendService,
	}

	return resources
}

// MultiCPU returns a deployment that requests 2 CPUs.
func MultiCPU() []any {
	const name = "multi-cpu"
	return []any{
		Deployment(name, "").
			WithLabels(WorkloadLabels(name, name)).
			WithSpec(
				DeploymentSpec().
					WithReplicas(1).
					WithSelector(
						LabelSelector().
							WithMatchLabels(WorkloadLabels(name, name)),
					).
					WithTemplate(
						PodTemplateSpec().
							WithLabels(WorkloadLabels(name, name)).
							WithSpec(
								PodSpec().
									WithContainers(
										Container().
											WithName("multi-cpu").
											WithImage("ghcr.io/edgelesssys/contrast/ubuntu:24.04@sha256:0f9e2b7901aa01cf394f9e1af69387e2fd4ee256fd8a95fb9ce3ae87375a31e6").
											WithCommand("/bin/sh", "-c", "sleep inf").
											WithResources(
												ResourceRequirements().
													WithRequests(corev1.ResourceList{
														corev1.ResourceMemory: resource.MustParse("200Mi"),
													}).
													// Explicitly set a CPU limit to test assignment of CPUs to VMs.
													WithLimits(corev1.ResourceList{
														corev1.ResourceMemory: resource.MustParse("200Mi"),
														corev1.ResourceCPU:    resource.MustParse("1"),
													}),
											),
									),
							),
					),
			),
	}
}

// Emojivoto returns resources for deploying Emojivoto application.
func Emojivoto(smMode serviceMeshMode) []any {
	const (
		emojiName   = "emoji"
		voteBotName = "vote-bot"
		votingName  = "voting"
		webName     = "web"
	)

	ns := ""
	var emojiSvcImage, emojiVotingSvcImage, emojiWebImage, emojiWebVoteBotImage, emojiSvcHost, votingSvcHost, emojiWebSvcHost string
	var memoryLimitMiB int64
	switch smMode {
	case ServiceMeshDisabled:
		// Source: https://github.com/3u13r/emojivoto/tree/8ba877681c297721cde63eb7be95c98c4c1186ee
		emojiSvcImage = "ghcr.io/edgelesssys/contrast/emojivoto-emoji-svc:coco-1@sha256:fa80600859cda06079a542632713b2cc67ed836e429753a799a6c313322d1426"
		emojiVotingSvcImage = "ghcr.io/edgelesssys/contrast/emojivoto-voting-svc:coco-1@sha256:bb7fbea32bf28c6201602b473bf7e0f40290642e3f783dcfa4b8e3c693531cba"
		emojiWebImage = "ghcr.io/edgelesssys/contrast/emojivoto-web:coco-1@sha256:0fd9bf6f7dcb99bdb076144546b663ba6c3eb457cbb48c1d3fceb591d207289c"
		emojiWebVoteBotImage = emojiWebImage
		emojiSvcHost = "emoji-svc:8080"
		votingSvcHost = "voting-svc:8080"
		emojiWebSvcHost = "web-svc:8080"
		// Our modified images are around 100MiB compressed.
		memoryLimitMiB = 600
	case ServiceMeshIngressEgress:
		emojiSvcImage = "docker.io/buoyantio/emojivoto-emoji-svc:v11@sha256:957949355653776b65fafc2ee22f737cd21e090d4ace63f3b99f6e16976f0458"
		emojiVotingSvcImage = "docker.io/buoyantio/emojivoto-voting-svc:v11@sha256:a57ac67af7a5b05988a38b49568eca6a078ef27a71c148c44c9db4efb1dac58b"
		emojiWebImage = "docker.io/buoyantio/emojivoto-web:v11@sha256:d21f9fdb794f754b076344ce01c4858c499617c952cc6a941ac3cefbf5ccedfd"
		emojiWebVoteBotImage = emojiWebImage
		emojiSvcHost = "127.137.0.1:8081"
		votingSvcHost = "127.137.0.2:8081"
		emojiWebSvcHost = "127.137.0.3:8081"
		// Upstream images are at most 75MiB compressed, but we're adding the service mesh image with 50MiB.
		memoryLimitMiB = 800
	default:
		panic(fmt.Sprintf("unknown service mesh mode: %s", smMode))
	}

	labels := func(name string) map[string]string {
		return map[string]string{
			KubernetesAppNameLabel:    name,
			KubernetesAppPartOfLabel:  "emojivoto",
			KubernetesAppVersionLabel: "v11",
		}
	}

	emoji := Deployment(emojiName, ns).
		WithLabels(labels(emojiName)).
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(labels(emojiName))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(labels(emojiName)).
						WithSpec(
							PodSpec().
								WithServiceAccountName(emojiName).
								WithContainers(
									Container().
										WithName("emoji-svc").
										WithImage(emojiSvcImage).
										WithPorts(
											ContainerPort().
												WithName("grpc").
												WithContainerPort(8080),
											ContainerPort().
												WithName("prom").
												WithContainerPort(8801),
										).
										WithEnv(EnvVar().WithName("GRPC_PORT").WithValue("8080")).
										WithEnv(EnvVar().WithName("PROM_PORT").WithValue("8801")).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(memoryLimitMiB),
										).
										WithReadinessProbe(
											Probe().
												WithInitialDelaySeconds(1).
												WithPeriodSeconds(5).
												WithTCPSocket(TCPSocketAction().
													WithPort(intstr.FromInt(8080))),
										),
								),
						),
				),
		)

	emojiService := ServiceForDeployment(emoji).
		WithName("emoji-svc").
		WithSpec(
			ServiceSpec().
				WithSelector(labels(emojiName)).
				WithPorts(
					ServicePort().
						WithName("grpc").
						WithPort(8080).
						WithTargetPort(intstr.FromInt(8080)),
					ServicePort().
						WithName("prom").
						WithPort(8801).
						WithTargetPort(intstr.FromInt(8801)),
				),
		)

	emojiserviceAccount := ServiceAccount(emojiName, ns).
		WithAPIVersion("v1").
		WithKind("ServiceAccount")

	voteBot := Deployment(voteBotName, ns).
		WithLabels(labels(voteBotName)).
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(labels(voteBotName))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(labels(voteBotName)).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("vote-bot").
										WithImage(emojiWebVoteBotImage).
										WithCommand("emojivoto-vote-bot").
										WithEnv(
											EnvVar().WithName("WEB_HOST").WithValue(emojiWebSvcHost),
											EnvVar().WithName("REQUEST_RATE").WithValue("10"), // speed up voting
										).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(memoryLimitMiB),
										),
								),
						),
				),
		)

	voting := Deployment(votingName, ns).
		WithLabels(labels(votingName)).
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(labels(votingName))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(labels(votingName)).
						WithSpec(
							PodSpec().
								WithServiceAccountName(votingName).
								WithContainers(
									Container().
										WithName("voting-svc").
										WithImage(emojiVotingSvcImage).
										WithPorts(
											ContainerPort().
												WithName("grpc").
												WithContainerPort(8080),
											ContainerPort().
												WithName("prom").
												WithContainerPort(8801),
										).
										WithEnv(EnvVar().WithName("GRPC_PORT").WithValue("8080")).
										WithEnv(EnvVar().WithName("PROM_PORT").WithValue("8801")).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(memoryLimitMiB),
										).
										WithReadinessProbe(
											Probe().
												WithInitialDelaySeconds(1).
												WithPeriodSeconds(5).
												WithTCPSocket(TCPSocketAction().
													WithPort(intstr.FromInt(8080))),
										),
								),
						),
				),
		)

	votingService := ServiceForDeployment(voting).
		WithName("voting-svc").
		WithSpec(
			ServiceSpec().
				WithSelector(labels(votingName)).
				WithPorts(
					ServicePort().
						WithName("grpc").
						WithPort(8080).
						WithTargetPort(intstr.FromInt(8080)),
					ServicePort().
						WithName("prom").
						WithPort(8801).
						WithTargetPort(intstr.FromInt(8801)),
				),
		)

	votingserviceAccount := ServiceAccount(votingName, ns).
		WithAPIVersion("v1").
		WithKind("ServiceAccount")

	web := Deployment(webName, ns).
		WithLabels(labels(webName)).
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(labels(webName))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(labels(webName)).
						WithSpec(
							PodSpec().
								WithServiceAccountName(webName).
								WithContainers(
									Container().
										WithName("web-svc").
										WithImage(emojiWebImage).
										WithPorts(
											ContainerPort().
												WithName("https").
												WithContainerPort(8080),
										).
										WithEnv(EnvVar().WithName("WEB_PORT").WithValue("8080")).
										WithEnv(EnvVar().WithName("EMOJISVC_HOST").WithValue(emojiSvcHost)).
										WithEnv(EnvVar().WithName("VOTINGSVC_HOST").WithValue(votingSvcHost)).
										WithEnv(EnvVar().WithName("INDEX_BUNDLE").WithValue("dist/index_bundle.js")).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(memoryLimitMiB),
										).
										WithReadinessProbe(
											applycorev1.Probe().
												WithHTTPGet(
													applycorev1.HTTPGetAction().
														WithPort(intstr.FromInt(8080)).
														WithScheme(corev1.URISchemeHTTPS),
												).
												WithInitialDelaySeconds(1).
												WithPeriodSeconds(5),
										),
								),
						),
				),
		)

	webService := ServiceForDeployment(web).
		WithName("web-svc").
		WithAnnotations(map[string]string{ExposeServiceAnnotationKey: "true"}).
		WithSpec(
			ServiceSpec().
				WithSelector(labels(webName)).
				WithType("ClusterIP").
				WithPorts(
					ServicePort().
						WithName("https").
						WithPort(443).
						WithTargetPort(intstr.FromInt(8080)),
				),
		)

	webserviceAccount := ServiceAccount(webName, ns).
		WithAPIVersion("v1").
		WithKind("ServiceAccount")

	resources := []any{
		emoji,
		emojiService,
		emojiserviceAccount,
		voteBot,
		voting,
		votingService,
		votingserviceAccount,
		web,
		webService,
		webserviceAccount,
	}

	if smMode == ServiceMeshDisabled {
		emoji.Spec.Template.Spec.Containers[0].
			WithEnv(EnvVar().WithName("EDG_CERT_PATH").WithValue("/contrast/tls-config/certChain.pem")).
			WithEnv(EnvVar().WithName("EDG_CA_PATH").WithValue("/contrast/tls-config/mesh-ca.pem")).
			WithEnv(EnvVar().WithName("EDG_KEY_PATH").WithValue("/contrast/tls-config/key.pem"))
		voting.Spec.Template.Spec.Containers[0].
			WithEnv(EnvVar().WithName("EDG_CERT_PATH").WithValue("/contrast/tls-config/certChain.pem")).
			WithEnv(EnvVar().WithName("EDG_CA_PATH").WithValue("/contrast/tls-config/mesh-ca.pem")).
			WithEnv(EnvVar().WithName("EDG_KEY_PATH").WithValue("/contrast/tls-config/key.pem"))
		web.Spec.Template.Spec.Containers[0].
			WithEnv(EnvVar().WithName("EDG_CERT_PATH").WithValue("/contrast/tls-config/certChain.pem")).
			WithEnv(EnvVar().WithName("EDG_CA_PATH").WithValue("/contrast/tls-config/mesh-ca.pem")).
			WithEnv(EnvVar().WithName("EDG_KEY_PATH").WithValue("/contrast/tls-config/key.pem")).
			WithEnv(EnvVar().WithName("EDG_DISABLE_CLIENT_AUTH").WithValue("true"))
		return resources
	}

	emoji.Spec.Template.WithAnnotations(map[string]string{
		SmIngressConfigAnnotationKey: "",
	})
	voting.Spec.Template.WithAnnotations(map[string]string{
		SmIngressConfigAnnotationKey: "",
	})
	web.Spec.Template.WithAnnotations(map[string]string{
		SmIngressConfigAnnotationKey: "web#8080#false",
		SmEgressConfigAnnotationKey:  "emoji#127.137.0.1:8081#emoji-svc:8080##voting#127.137.0.2:8081#voting-svc:8080",
	})
	voteBot.Spec.Template.WithAnnotations(map[string]string{
		SmIngressConfigAnnotationKey: "DISABLED",
		SmEgressConfigAnnotationKey:  "web#127.137.0.3:8081#web-svc:443",
	})

	return resources
}

// VolumeStatefulSet returns a stateful set for testing volume mounts and the
// mounting of encrypted luks volumes using the workload-secret.
func VolumeStatefulSet() []any {
	const name = "volume-tester"
	vss := StatefulSet(name, "").
		WithSpec(
			StatefulSetSpec().
				WithPersistentVolumeClaimRetentionPolicy(applyappsv1.StatefulSetPersistentVolumeClaimRetentionPolicy().
					WithWhenDeleted(appsv1.DeletePersistentVolumeClaimRetentionPolicyType).
					WithWhenScaled(appsv1.DeletePersistentVolumeClaimRetentionPolicyType)).
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(name, name))).
				WithServiceName(name).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(name, name)).
						WithAnnotations(map[string]string{SecurePVAnnotationKey: "state:share"}).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("volume-tester").
										WithImage("ghcr.io/edgelesssys/contrast/initializer:latest").
										WithCommand("/bin/sh", "-c", "sleep inf").
										WithVolumeMounts(
											VolumeMount().
												WithName("share").
												WithMountPath("/state").
												WithMountPropagation(corev1.MountPropagationHostToContainer),
										).
										WithResources(
											ResourceRequirements().
												// The memory limit here does not need to take the image into
												// account, since it's already pulled for the initializer
												// container.
												WithMemoryLimitAndRequest(50),
										),
								),
						),
				).
				WithVolumeClaimTemplates(
					PersistentVolumeClaim("state", "").
						WithSpec(
							applycorev1.PersistentVolumeClaimSpec().
								WithVolumeMode(corev1.PersistentVolumeBlock).
								WithAccessModes(corev1.ReadWriteOnce).
								WithResources(
									VolumeResourceRequirements().
										// This tests the lower end of the supported volume size range. Larger
										// volumes are implicitly tested through the imagestore.
										WithStorageRequest("25Mi"),
								),
						),
				),
		)

	return []any{vss}
}

// MySQL returns the resources for deploying a MySQL database
// with an encrypted luks volume using the workload-secret.
func MySQL() []any {
	const (
		backendName = "mysql-backend"
		clientName  = "mysql-client"
		component   = "mysql"
	)
	backend := StatefulSet("mysql-backend", "").
		WithSpec(
			StatefulSetSpec().
				WithPersistentVolumeClaimRetentionPolicy(applyappsv1.StatefulSetPersistentVolumeClaimRetentionPolicy().
					WithWhenDeleted(appsv1.DeletePersistentVolumeClaimRetentionPolicyType).
					WithWhenScaled(appsv1.DeletePersistentVolumeClaimRetentionPolicyType)).
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(backendName, component))).
				WithServiceName("mysql-backend").
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(backendName, component)).
						WithAnnotations(map[string]string{
							SmIngressConfigAnnotationKey: "",
							SecurePVAnnotationKey:        "state:share",
						}).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("mysql-backend").
										WithImage("docker.io/library/mysql:9.7.1@sha256:ad88e1c86cbf12ef52d0a0360cd4b774d22956c5ee9c565645fb019d7aacb6c3").
										WithEnv(NewEnvVar("MYSQL_ALLOW_EMPTY_PASSWORD", "1")).
										WithPorts(
											ContainerPort().
												WithName("mysql").
												WithContainerPort(3306),
										).
										WithVolumeMounts(
											VolumeMount().
												WithName("share").
												WithMountPath("/var/lib/mysql").
												WithMountPropagation(corev1.MountPropagationHostToContainer),
										).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(3000),
										).
										WithReadinessProbe(
											applycorev1.Probe().
												WithExec(
													applycorev1.ExecAction().WithCommand(
														"sh", "-c", "mysqladmin ping -h 127.0.0.1 -u root --silent",
													),
												).
												WithInitialDelaySeconds(5).
												WithPeriodSeconds(5),
										),
								).
								WithVolumes(
									applycorev1.Volume().
										WithName("share").
										WithEmptyDir(applycorev1.EmptyDirVolumeSource().WithMedium(corev1.StorageMediumMemory)),
								),
						),
				).
				WithVolumeClaimTemplates(
					PersistentVolumeClaim("state", "").
						WithSpec(
							applycorev1.PersistentVolumeClaimSpec().
								WithVolumeMode(corev1.PersistentVolumeBlock).
								WithAccessModes(corev1.ReadWriteOnce).
								WithResources(
									VolumeResourceRequirements().
										WithStorageRequest("1Gi"),
								),
						),
				),
		)

	backendService := ServiceForStatefulSet(backend)

	clientCmd := `#!/bin/bash
while ! mysqladmin ping -h 127.137.0.1 -u root --silent; do
	echo "Waiting for MySQL server ...";
	sleep 5;
done
mysql -h 127.137.0.1 -u root -e "CREATE DATABASE my_db;"
mysql -h 127.137.0.1 -u root -D my_db -e "CREATE TABLE my_table (id INT NOT NULL AUTO_INCREMENT, uuid CHAR(36), PRIMARY KEY (id));"
while true; do
	mysql -h 127.137.0.1 -u root -D my_db -e "INSERT INTO my_table (uuid) VALUES (UUID());"
	mysql -h 127.137.0.1 -u root -D my_db -e "SELECT * FROM my_table;"
	touch /done
	sleep 5;
done
`

	client := Deployment(clientName, "").
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(clientName, component))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(clientName, component)).
						WithAnnotations(map[string]string{SmEgressConfigAnnotationKey: "mysql-backend#127.137.0.1:3306#mysql-backend:3306"}).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("mysql-client").
										WithImage("docker.io/library/mysql:9.7.1@sha256:ad88e1c86cbf12ef52d0a0360cd4b774d22956c5ee9c565645fb019d7aacb6c3").
										WithEnv(NewEnvVar("MYSQL_ALLOW_EMPTY_PASSWORD", "1")).
										WithCommand("/bin/sh", "-c", clientCmd).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(3000),
										).
										WithVolumeMounts(
											VolumeMount().
												WithName("dummy").
												WithMountPath("/var/lib/mysql"),
										).
										WithReadinessProbe(
											applycorev1.Probe().
												WithExec(
													applycorev1.ExecAction().WithCommand(
														"sh", "-c", "test -f /done",
													),
												).
												WithInitialDelaySeconds(5).
												WithPeriodSeconds(5),
										),
								).
								WithVolumes(
									applycorev1.Volume().
										WithName("dummy").
										WithEmptyDir(applycorev1.EmptyDirVolumeSource().WithMedium(corev1.StorageMediumMemory)),
								),
						),
				),
		)

	return []any{
		backend,
		backendService,
		client,
	}
}

// GPU returns the resources for deploying a GPU test pod.
//
// gpuClass must be a vendor/class pair, like nvidia.com/GB100_B200.
// gpuQuantity is the number of GPUs.
// withBlockDevice adds a block device to the non-GPU container as a regression test.
func GPU(name string, gpuClass string, gpuQuantity int64, withBlockDevice bool) []any {
	component := "gpu-test"
	tester := Deployment(name, "").
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(name, component))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(name, component)).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("gpu-tester-direct"). // This container directly requests a GPU.
										WithImage("ghcr.io/edgelesssys/contrast/ubuntu:24.04@sha256:0f9e2b7901aa01cf394f9e1af69387e2fd4ee256fd8a95fb9ce3ae87375a31e6").
										WithCommand("/bin/sh", "-c", "sleep inf").
										WithResources(
											ResourceRequirements().
												WithMemoryRequest(500). // This accounts for nvidia-smi and the guest pull overhead.
												WithLimits(corev1.ResourceList{
													corev1.ResourceMemory:         fromPtr(resource.NewQuantity(500*1024*1024, resource.BinarySI)),
													corev1.ResourceName(gpuClass): *resource.NewQuantity(gpuQuantity, resource.DecimalExponent),
												}),
										),
									Container().
										WithName("gpu-tester-indirect"). // This container indirectly shares the GPU through the NVIDIA_VISIBLE_DEVICES env var.
										WithImage("ghcr.io/edgelesssys/contrast/ubuntu:24.04@sha256:0f9e2b7901aa01cf394f9e1af69387e2fd4ee256fd8a95fb9ce3ae87375a31e6").
										WithCommand("/bin/sh", "-c", "sleep inf").
										WithEnv(
											EnvVar().
												WithName("NVIDIA_VISIBLE_DEVICES").WithValue("all"),
										).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(500),
										),
									Container().
										WithName("no-gpu"). // This container should not get a GPU mount because it does not set NVIDIA_VISIBLE_DEVICES.
										WithImage("ghcr.io/edgelesssys/contrast/ubuntu:24.04@sha256:0f9e2b7901aa01cf394f9e1af69387e2fd4ee256fd8a95fb9ce3ae87375a31e6").
										WithCommand("/bin/sh", "-c", "sleep inf").
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(100),
										).
										// This volume is added as a regression test to ensure that block
										// devices don't interfere with GPUs.
										WithVolumeDevices(
											applycorev1.VolumeDevice().
												WithName("ephemeral-pvc").
												WithDevicePath("/dev/csi0"),
										),
								).
								WithVolumes(
									Volume().
										WithName("ephemeral-pvc").
										WithEphemeral(
											applycorev1.EphemeralVolumeSource().WithVolumeClaimTemplate(
												applycorev1.PersistentVolumeClaimTemplate().
													WithSpec(
														applycorev1.PersistentVolumeClaimSpec().
															WithAccessModes(corev1.ReadWriteOnce).
															WithVolumeMode(corev1.PersistentVolumeBlock).
															WithResources(applycorev1.VolumeResourceRequirements().WithRequests(corev1.ResourceList{
																corev1.ResourceName("storage"): resource.MustParse("10Mi"),
															})),
													),
											),
										),
								),
						),
				),
		)
	if !withBlockDevice {
		tester.Spec.Template.Spec.Volumes = nil
		for i := range tester.Spec.Template.Spec.Containers {
			container := &tester.Spec.Template.Spec.Containers[i]
			if container.Name != nil && *container.Name == "no-gpu" {
				container.VolumeDevices = nil
				break
			}
		}
	}

	return []any{tester}
}

// Vault returns the resources for deploying a user managed vault.
func Vault(namespace string) []any {
	const (
		serverName = "vault"
		clientName = "vault-client"
		component  = "vault"

		vaultImage = "quay.io/openbao/openbao:2.7.3@sha256:ba4b133eb9586630024e71a617e66f37f29cc3534cdd46a6233e098ceded8dc9"

		vaultServerEntrypoint = `set -e
config=/dev/shm/config.hcl
printf "%s" "${VAULT_CONFIG}" >"${config}"
bao server -config="${config}" -log-file=/dev/null
`

		vaultClientEntrypoint = `until
  bao login -method=cert -ca-cert /contrast/tls-config/mesh-ca.pem -client-cert /contrast/tls-config/certChain.pem -client-key /contrast/tls-config/key.pem name=coordinator
do
  sleep 5
done
bao kv get kv/hello || exit 1
touch /done
sleep inf
`
		vaultConfig = `ui = true

storage "pebbledb" {
        path = "/openbao/file"
}

listener "tcp" {
  address            = "0.0.0.0:8200"
  tls_cert_file      = "/contrast/tls-config/certChain.pem"
  tls_key_file       = "/contrast/tls-config/key.pem"
}

seal "transit" {
  address         = "https://coordinator:8200"
  disable_renewal = "true"
  key_name        = "vault_unsealing"
  mount_path      = "transit/"
  tls_ca_cert	  = "/contrast/tls-config/mesh-ca.pem"
  tls_client_cert = "/contrast/tls-config/certChain.pem"
  tls_client_key  = "/contrast/tls-config/key.pem"
}
`
	)

	// Both containers need to read the initializer's root-owned, mode 0400 TLS key.
	vaultSecurityContext := SecurityContext().WithRunAsUser(0)
	vaultSfSets := StatefulSet(serverName, namespace).
		WithSpec(
			StatefulSetSpec().
				WithPersistentVolumeClaimRetentionPolicy(applyappsv1.StatefulSetPersistentVolumeClaimRetentionPolicy().
					WithWhenDeleted(appsv1.DeletePersistentVolumeClaimRetentionPolicyType).
					WithWhenScaled(appsv1.DeletePersistentVolumeClaimRetentionPolicyType)).
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(serverName, component))).
				WithServiceName("vault").
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(serverName, component)).
						WithAnnotations(map[string]string{
							WorkloadSecretIDAnnotationKey: "vault_unsealing",
							SecurePVAnnotationKey:         "state:share",
						}).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("openbao-server").
										WithImage(vaultImage).
										WithSecurityContext(vaultSecurityContext).
										WithCommand("/bin/sh", "-c", vaultServerEntrypoint).
										WithEnvFrom(applycorev1.EnvFromSource().
											WithConfigMapRef(
												applycorev1.ConfigMapEnvSource().
													WithName("vault-config"),
											)).
										// Probe passes when Vault is capable of introspection: https://developer.hashicorp.com/vault/api-docs/system/seal-status.
										WithStartupProbe(
											applycorev1.Probe().
												WithHTTPGet(
													applycorev1.HTTPGetAction().
														WithPort(intstr.FromInt(8200)).
														WithScheme(corev1.URISchemeHTTPS).
														WithPath("/v1/sys/seal-status"),
												).
												WithInitialDelaySeconds(1).
												WithPeriodSeconds(1).
												WithFailureThreshold(10),
										).
										WithReadinessProbe(
											applycorev1.Probe().
												WithHTTPGet(
													applycorev1.HTTPGetAction().
														WithPort(intstr.FromInt(8200)).
														WithScheme(corev1.URISchemeHTTPS).
														WithPath("/v1/sys/seal-status"),
												).
												WithPeriodSeconds(2),
										).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(500),
										).WithVolumeMounts(
										VolumeMount().
											WithName("share").WithMountPath("/openbao/file").WithMountPropagation(corev1.MountPropagationHostToContainer),
										VolumeMount().
											WithName("logs").WithMountPath("/openbao/logs"),
									).WithPorts(
										ContainerPort().
											WithName("vault-listener").
											WithContainerPort(8200),
									),
								).WithVolumes(
								Volume().WithName("logs").WithEmptyDir(
									applycorev1.EmptyDirVolumeSource().WithMedium(corev1.StorageMediumMemory),
								),
							),
						),
				).
				WithVolumeClaimTemplates(
					PersistentVolumeClaim("state", "").
						WithSpec(
							applycorev1.PersistentVolumeClaimSpec().
								WithVolumeMode(corev1.PersistentVolumeBlock).
								WithAccessModes(corev1.ReadWriteOnce).
								WithResources(
									VolumeResourceRequirements().
										WithStorageRequest("1Gi"),
								),
						),
				),
		)
	vaultService := ServiceForStatefulSet(vaultSfSets).
		WithAnnotations(map[string]string{ExposeServiceAnnotationKey: "true"})
	vaultService.Spec.WithPublishNotReadyAddresses(true)

	configMap := ConfigMap("vault-config", namespace).WithData(
		map[string]string{
			"VAULT_CONFIG": vaultConfig,
		},
	)

	client := Deployment(clientName, namespace).
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(clientName, component))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(clientName, component)).
						WithSpec(
							PodSpec().
								WithVolumes(
									Volume().WithName("logs").WithEmptyDir(applycorev1.EmptyDirVolumeSource().WithMedium(corev1.StorageMediumMemory)),
									Volume().WithName("file").WithEmptyDir(applycorev1.EmptyDirVolumeSource().WithMedium(corev1.StorageMediumMemory)),
								).
								WithContainers(
									Container().
										WithName("vault-client").
										WithImage(vaultImage).
										WithSecurityContext(vaultSecurityContext).
										WithCommand("/bin/sh", "-c", vaultClientEntrypoint).
										WithEnv(
											EnvVar().WithName("VAULT_ADDR").WithValue("https://vault:8200"),
											EnvVar().WithName("VAULT_CACERT").WithValue("/contrast/tls-config/mesh-ca.pem"),
											EnvVar().WithName("VAULT_CLIENT_CERT").WithValue("/contrast/tls-config/certChain.pem"),
											EnvVar().WithName("VAULT_CLIENT_KEY").WithValue("/contrast/tls-config/key.pem"),
										).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(500),
										).
										WithVolumeMounts(
											VolumeMount().WithName("logs").WithMountPath("/openbao/logs"),
											VolumeMount().WithName("file").WithMountPath("/openbao/file"),
										).
										WithReadinessProbe(
											applycorev1.Probe().
												WithExec(
													applycorev1.ExecAction().WithCommand(
														"sh", "-c", "test -f /done",
													),
												).
												WithInitialDelaySeconds(5).
												WithPeriodSeconds(5),
										),
								),
						),
				),
		)

	return []any{vaultSfSets, vaultService, configMap, client}
}

// MemDump returns the resources for the memdump test.
func MemDump() []any {
	const (
		listenerName = "listener"
		senderName   = "sender"
		component    = "memdump"
	)
	ns := ""
	listener := Deployment(listenerName, ns).
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(listenerName, component))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(listenerName, component)).
						WithAnnotations(map[string]string{
							SmIngressConfigAnnotationKey: "netcat#8000#false",
						}).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("listener").
										WithImage("ghcr.io/edgelesssys/contrast/memdump:latest").
										WithCommand("/bin/sh", "-c", "socat TCP-LISTEN:8000,fork,reuseaddr FILE:/dev/shm/data,create,append").
										WithPorts(
											ContainerPort().
												WithName("netcat").
												WithContainerPort(8000),
										).
										WithReadinessProbe(
											Probe().
												WithInitialDelaySeconds(1).
												WithPeriodSeconds(5).
												WithTCPSocket(
													TCPSocketAction().
														WithPort(intstr.FromInt(8000)),
												),
										).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(1500),
										),
								),
						),
				),
		)

	listenerService := ServiceForDeployment(listener)

	sender := Deployment(senderName, ns).
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(senderName, component))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(senderName, component)).
						WithAnnotations(map[string]string{
							SmEgressConfigAnnotationKey: "netcat#127.137.0.1:8000#listener:8000",
						}).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("sender").
										WithImage("ghcr.io/edgelesssys/contrast/memdump:latest").
										WithCommand("/bin/sh", "-c", "sleep inf").
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(1500),
										),
								),
						),
				),
		)

	resources := []any{
		listener,
		listenerService,
		sender,
	}

	return resources
}

// MemDumpTester returns the non-cc resources for the memdump test.
func MemDumpTester() []any {
	const (
		name      = "memdump"
		component = "memdump"
	)
	memdump := Deployment(name, "").
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(name, component))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(name, component)).
						WithSpec(
							PodSpec().
								WithHostPID(true).
								WithContainers(
									Container().
										WithName("memdump").
										WithImage("ghcr.io/edgelesssys/contrast/memdump:latest").
										WithCommand("/bin/sh", "-c", "sleep inf").
										WithVolumeMounts(
											VolumeMount().
												WithName("host").
												WithMountPath("/host"),
										).
										WithSecurityContext(SecurityContext().WithPrivileged(true).SecurityContextApplyConfiguration),
								).
								WithVolumes(
									Volume().WithName("host").WithHostPath(
										applycorev1.HostPathVolumeSource().
											WithPath("/").
											WithType(corev1.HostPathDirectory),
									),
								),
						),
				),
		)

	return []any{memdump}
}

// AuthenticatedPullTester returns the resources for the imagepuller-auth test.
func AuthenticatedPullTester(name string) any {
	const component = "imagepuller-auth-test"
	deployment := Deployment(name, "").
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(name, component))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(name, component)).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("my-image-is-private").
										WithImage("ghcr.io/edgelesssys/bash-private@sha256:44ddf003cf6d966487da334edf972c55e91d1aa30db5690ad0445b459cbca924").
										WithCommand("bash", "-c", "sleep infinity").
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(100),
										),
								),
						),
				),
		)

	return deployment
}

// Containerd11644ReproducerTesters returns the resources for the reproducer test for containerd issue #11644.
func Containerd11644ReproducerTesters(name string) (*applyappsv1.DeploymentApplyConfiguration, *applyappsv1.DeploymentApplyConfiguration) {
	const component = "containerd-11644-reproducer"
	runcName := fmt.Sprintf("%s-runc", name)
	runc := Deployment(runcName, "").
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(runcName, component))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(runcName, component)).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("runc-by-tag").
										WithImage("ghcr.io/edgelesssys/contrast/containerd-reproducer:latest-tag").
										WithCommand("bash", "-c", "sleep infinity").
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(200),
										),
								),
						),
				),
		)

	ccName := fmt.Sprintf("%s-cc", name)
	cc := Deployment(ccName, "").
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(ccName, component))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(ccName, component)).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("cc-by-digest").
										WithImage("ghcr.io/edgelesssys/contrast/containerd-reproducer:latest-digest").
										WithCommand("bash", "-c", "sleep infinity").
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(200),
										),
								),
						),
				),
		)

	return runc, cc
}

// IPSec returns the resources for testing IPSec tunnels with strongSwan.
func IPSec() []any {
	const name = "ipsec"
	deploy := Deployment(name, "").
		WithSpec(
			DeploymentSpec().
				WithReplicas(2).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(name, name))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(name, name)).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName("ipsec").
										WithImage("ghcr.io/edgelesssys/contrast/strongswan:latest").
										WithSecurityContext(SecurityContext().WithPrivileged(true).SecurityContextApplyConfiguration).
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(800),
										),
								),
						),
				),
		)

	return []any{deploy}
}

// DeploymentWithRuntimeClass returns a example with the given runtimeClassName.
func DeploymentWithRuntimeClass(name, runtimeClassName string) any {
	return Deployment(name, "").
		WithSpec(
			DeploymentSpec().
				WithReplicas(1).
				WithSelector(LabelSelector().WithMatchLabels(WorkloadLabels(name, name))).
				WithTemplate(
					PodTemplateSpec().
						WithLabels(WorkloadLabels(name, name)).
						WithSpec(
							PodSpec().
								WithContainers(
									Container().
										WithName(name).
										WithImage("ghcr.io/edgelesssys/bash@sha256:cabc70d68e38584052cff2c271748a0506b47069ebbd3d26096478524e9b270b").
										WithCommand("/usr/local/bin/bash", "-c", "sleep infinity").
										WithResources(
											ResourceRequirements().
												WithMemoryLimitAndRequest(100),
										),
								).
								WithRuntimeClassName(runtimeClassName),
						),
				),
		)
}
