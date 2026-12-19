package config

import (
	"time"

	"github.com/meshery/meshkit/broker"
)

var (
	Server = map[string]string{
		"name":      "meshery-meshsync",
		"port":      "11000",
		"version":   "latest",
		"startedat": time.Now().String(),
	}

	DefaultPublishingSubject = "meshery.meshsync.core"

	Pipelines = map[string]PipelineConfigs{
		GlobalResourceKey: []PipelineConfig{
			// Core Resources
			{
				Name:      "namespaces.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			{
				Name:      "configmaps.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			{
				Name:      "nodes.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			{
				Name:      "secrets.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			{
				Name:      "persistentvolumes.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			{
				Name:      "persistentvolumeclaims.v1.",
				PublishTo: DefaultPublishingSubject,
			},
		},
		LocalResourceKey: []PipelineConfig{
			// Core Resources
			{
				Name:      "replicasets.v1.apps",
				PublishTo: DefaultPublishingSubject,
			},
			{
				Name:      "pods.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			{
				Name:      "services.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			{
				Name:      "deployments.v1.apps",
				PublishTo: DefaultPublishingSubject,
			},
			{
				Name:      "statefulsets.v1.apps",
				PublishTo: DefaultPublishingSubject,
			},
			{
				Name:      "daemonsets.v1.apps",
				PublishTo: DefaultPublishingSubject,
			},
			// Added Ingress support
			{
				Name:      "ingresses.v1.networking.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added
			{
				Name:      "ingressclasses.v1.networking.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added endpoint support
			{
				Name:      "endpoints.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			// Added endpointslice support
			{
				Name:      "endpointslices.v1.discovery.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added container support
			{
				Name:      "container.v1.core",
				PublishTo: DefaultPublishingSubject,
			},
			// Added job  support
			{
				Name:      "jobs.v1.batch",
				PublishTo: DefaultPublishingSubject,
			},
			// Added service APIs support
			{
				Name:      "service.apis",
				PublishTo: DefaultPublishingSubject,
			},
			// Added  csidriver support
			{
				Name:      "csidrivers.v1.storage.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added csinode  support
			{
				Name:      "csinodes.v1.storage.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added  csistoragecapacity support
			{
				Name:      "csistoragecapacities.v1.storage.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added volume support
			{
				Name:      "volume.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			// Added volumeattributesclass support
			{
				Name:      "volumeattributesclasses.v1alpha1.storage.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added clustertrustbundle support
			{
				Name:      "clustertrustbundles.v1alpha1.certificates.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added  controllerversion support
			{
				Name:      "controllerrevisions.v1.apps",
				PublishTo: DefaultPublishingSubject,
			},
			// Added customresourcedefinitions support
			{
				Name:      "customresourcedefinitions.v1.apiextensions.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added  event support
			{
				Name:      "events.v1.events.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added limitrange support
			{
				Name:      "limitranges.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			// Added horizontalpodautoscaler support
			{
				Name:      "horizontalpodautoscalers.v2.autoscaling",
				PublishTo: DefaultPublishingSubject,
			},
			// Added mutatingwebhookconfiguration support
			{
				Name:      "mutatingwebhookconfigurations.v1.admissionregistration.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added podschedulingcontext support
			{
				Name:      "podschedulingcontexts.v1alpha2.resource.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added podtemplate support
			{
				Name:      "podtemplates.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			// Added poddistruptionbudget support
			{
				Name:      "poddisruptionbudgets.v1.policy",
				PublishTo: DefaultPublishingSubject,
			},
			// Added priorityclass support
			{
				Name:      "priorityclasses.v1.scheduling.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added resourceclaim support
			{
				Name:      "resourceclaims.v1alpha2.resource.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added resourceclaimtemplate support
			{
				Name:      "resourceclaimtemplates.v1alpha2.resource.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added resourceclass support
			{
				Name:      "resourceclasses.v1alpha2.resource.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added ValidatingWebhookConfiguration support
			{
				Name:      "validatingwebhookconfigurations.v1.admissionregistration.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added ValidatingAdmissionPolicy support
			{
				Name:      "validatingadmissionpolicies.v1beta1.admissionregistration.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added ValidatingAdmissionPolicyBinding support
			{
				Name:      "validatingadmissionpolicybindings.v1beta1.admissionregistration.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added  binding support
			{
				Name:      "binding.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			// Added certificatesigningrequest support
			{
				Name:      "certificatesigningrequests.v1.certificates.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},

			// Added clusterrolebinding support
			{
				Name:      "clusterrolebindings.v1.rbac.authorization.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added componentstatus support
			{
				Name:      "componentstatuses.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			// Added flowschema support
			{
				Name:      "flowschemas.v1.flowcontrol.apiserver.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added IPAddress support
			{
				Name:      "ipaddresses.v1alpha1.networking.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added Lease support
			{
				Name:      "leases.v1.coordination.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added LocalSubjectAccessReview support
			{
				Name:      "localsubjectaccessreview.v1.authorization.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added Node support
			{
				Name:      "node.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			// Added NetworkPolicy support
			{
				Name:      "networkpolicies.v1.networking.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added PriorityLevelConfiguration support
			{
				Name:      "prioritylevelconfigurations.v1.flowcontrol.apiserver.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added resourcequota support
			{
				Name:      "resourcequotas.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			// Added Role support
			{
				Name:      "roles.v1.rbac.authorization.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added RoleBinding support
			{
				Name:      "rolebindings.v1.rbac.authorization.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added runtimeclass support
			{
				Name:      "runtimeclasses.v1.node.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added SelfSubjectAccessReview support
			{
				Name:      "selfsubjectaccessreview.v1.authorization.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added SelfSubjectReview support
			{
				Name:      "selfsubjectreview.v1.authentication.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added selfsubjectrulesreview support
			{
				Name:      "selfsubjectrulesreview.v1.authorization.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added ServiceAccount support
			{
				Name:      "serviceaccounts.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			// Added ServiceCIDR support
			{
				Name:      "servicecidrs.v1alpha1.networking.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added StorageVersion support
			{
				Name:      "storageversions.v1alpha1.internal.apiserver.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added subjectaccessreview support
			{
				Name:      "subjectaccessreview.v1.authorization.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added TokenRequest support
			{
				Name:      "tokenrequest.v1.authentication.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added TokenReview support
			{
				Name:      "tokenreview.v1.authentication.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added cronJob support
			{
				Name:      "cronjobs.v1.batch",
				PublishTo: DefaultPublishingSubject,
			},
			// Added ReplicationController support
			{
				Name:      "replicationcontrollers.v1.",
				PublishTo: DefaultPublishingSubject,
			},
			// Added storageClass support
			{
				Name:      "storageclasses.v1.storage.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added ClusterRole support
			{
				Name:      "clusterroles.v1.rbac.authorization.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added VolumeAttachment support
			{
				Name:      "volumeattachments.v1.storage.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
			// Added apiservice support
			{
				Name:      "apiservices.v1.apiregistration.k8s.io",
				PublishTo: DefaultPublishingSubject,
			},
		},
	}

	Listeners = map[string]ListenerConfig{
		LogStream: {
			Name:           LogStream,
			ConnectionName: "meshsync-logstream",
			PublishTo:      "meshery.meshsync.logs",
		},
		ExecShell: {
			Name:           ExecShell,
			ConnectionName: "meshsync-exec",
			PublishTo:      "meshery.meshsync.exec",
		},
		RequestStream: {
			Name:           RequestStream,
			ConnectionName: "meshsync-request-stream",
			SubscribeTo:    "meshery.meshsync.request",
		},
	}

	// DefaultEvents is the canonical set of event types the default and
	// blacklist-configured pipelines watch. These MUST be the broker wire values
	// (broker.Add == "ADDED", broker.Update == "MODIFIED", broker.Delete ==
	// "DELETED") because publishItem compares them verbatim against the event
	// type the broker delivers - `slices.Contains(config.Events, string(evtype))`.
	// The earlier "ADD"/"UPDATE"/"DELETE" literals never matched, so every event
	// was silently dropped for pipelines configured via the blacklist path.
	// Sourcing them from the broker constants keeps them from drifting again.
	DefaultEvents = []string{string(broker.Add), string(broker.Update), string(broker.Delete)}
)

func init() {
	// The pipeline templates above deliberately omit per-resource Events: the
	// whitelist path fills them from user config and the blacklist path fills
	// them with DefaultEvents. But these same templates are also seeded directly
	// as the runtime config when no meshsync CRD config is available - for
	// example when a CRD read/parse error leaves crdConfigs nil (see
	// pkg/lib/meshsync). With an empty Events set, publishItem's
	// slices.Contains(Events, string(evtype)) never matches and discovery
	// silently produces nothing. Backfill the canonical default so the default
	// pipelines are safe to use standalone.
	for _, pipelines := range Pipelines {
		for i := range pipelines {
			if len(pipelines[i].Events) == 0 {
				pipelines[i].Events = DefaultEvents
			}
			// Mark existing default Global/Local entries explicitly as Tier 1
			// without changing current discovery behavior.
			if pipelines[i].Tier == TierUnspecified {
				pipelines[i].Tier = Tier1
			}
		}
	}
}
