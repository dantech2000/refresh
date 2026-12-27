package health

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/dantech2000/refresh/internal/apidoc"
)

// criticalNamespaces hold the pods that every node needs. The PDB coverage
// check leaves them out too; "default" is not one of them: real workloads
// run there.
var criticalNamespaces = []string{"kube-system", "kube-public", "kube-node-lease"}

// minRunningPodPercent is the share of the critical pods that must be
// Running and ready for a warning rather than a failure.
const minRunningPodPercent = 90

// kubeletShutdownMessage is what the kubelet writes on a pod it ended for
// a node shutdown.
const kubeletShutdownMessage = "Pod was terminated in response to imminent node shutdown."

// Workloads checks that the pods of the system namespaces are Running
// with every container ready. A Succeeded pod, and a Failed pod that an
// eviction or a node shutdown left behind, do not count: they stay until
// garbage collection and say nothing about their replacements.
func Workloads() Check {
	return Check{Name: "Workloads", Blocking: true, FailClosed: true, Needs: Needs{Kube: true}, Run: runWorkloads}
}

func runWorkloads(_ context.Context, in *Input) Result {
	var (
		total, running int
		problems       []finding
		details        []string
		failures       []apidoc.Failure
		unread         []string
	)
	// The three lists in one round trip.
	reads := make([]func(), len(criticalNamespaces))
	for i, ns := range criticalNamespaces {
		reads[i] = func() { _, _ = in.reads.Pods(ns) }
	}
	together(reads...)
	for _, ns := range criticalNamespaces {
		pods, err := in.reads.Pods(ns)
		if err != nil {
			failures = append(failures, kubeFailure(in.Snapshot.Cluster.Name, "listing pods in "+ns, err))
			unread = append(unread, ns)
			continue
		}
		nsTotal, nsRunning, nsProblems := countPods(ns, pods.Items)
		total += nsTotal
		running += nsRunning
		problems = append(problems, nsProblems...)
		details = append(details, fmt.Sprintf("%s: %d/%d pods running", ns, nsRunning, nsTotal))
	}
	r := evaluateWorkloads(total, running, problems)
	r.Details = append(details, r.Details...)
	if len(unread) == 0 {
		return r
	}
	r.Failures = failures
	if r.Outcome != Fail {
		r.Outcome = Unreadable
	}
	r.Message += "; not read: " + strings.Join(unread, ", ")
	return r
}

// countPods counts the pods of namespace ns that count, and the ones of
// them that are Running with every container ready. It returns a finding
// for each of the others, in the order of pods. A Succeeded pod and a
// stale Failed pod do not count.
func countPods(ns string, pods []corev1.Pod) (total, running int, problems []finding) {
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase == corev1.PodSucceeded || staleFailedPod(pod) {
			continue
		}
		total++
		problem := podProblem(pod)
		if problem == "" {
			running++
			continue
		}
		name := ns + "/" + pod.Name
		problems = append(problems, finding{name: name, text: name + " (" + problem + ")"})
	}
	return total, running, problems
}

// evaluateWorkloads is the rule, apart from the reads.
func evaluateWorkloads(total, running int, problems []finding) Result {
	r := Result{Findings: findingNames(problems)}
	texts := strings.Join(findingTexts(problems), ", ")
	switch {
	case total == 0:
		r.Outcome, r.Message = Warn, "no pods in the system namespaces"
	case len(problems) == 0:
		r.Outcome, r.Message = Pass, fmt.Sprintf("%d/%d pods running in the system namespaces", running, total)
	case running*100 >= total*minRunningPodPercent:
		r.Outcome, r.Message = Warn, fmt.Sprintf("%d/%d system pods running; %s", running, total, texts)
	default:
		r.Outcome, r.Message = Fail, fmt.Sprintf("%d/%d system pods running; %s", running, total, texts)
	}
	return r
}

// podProblem says what is wrong with a pod, or "" for a Running pod whose
// containers are all ready.
func podProblem(pod *corev1.Pod) string {
	if pod.Status.Phase == "" {
		return "phase unknown"
	}
	if pod.Status.Phase != corev1.PodRunning {
		return string(pod.Status.Phase)
	}
	if len(pod.Status.ContainerStatuses) == 0 || len(pod.Status.ContainerStatuses) < len(pod.Spec.Containers) {
		return "container readiness unknown"
	}
	for _, c := range pod.Status.ContainerStatuses {
		if !c.Ready {
			return "containers not ready"
		}
	}
	return ""
}

// staleFailedPod reports whether a Failed pod was left behind by an
// eviction or a node shutdown. "Terminated" is a generic reason, so it
// counts only with the DisruptionTarget condition of the kubelet or its
// shutdown message.
func staleFailedPod(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodFailed {
		return false
	}
	switch pod.Status.Reason {
	case "Evicted", "Shutdown", "NodeShutdown":
		return true
	case "Terminated":
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue && c.Reason == corev1.PodReasonTerminationByKubelet {
				return true
			}
		}
		return pod.Status.Message == kubeletShutdownMessage
	}
	return false
}
