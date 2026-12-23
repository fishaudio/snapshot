// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ai-dynamo/snapshot/api/podcontract"
	snapshotv1alpha1 "github.com/ai-dynamo/snapshot/api/v1alpha1"
)

type restoreOptions struct {
	ManifestPath   string
	Namespace      string
	KubeContext    string
	SnapshotName   string
	SeccompProfile string
}

func runRestoreFlow(ctx context.Context, opts restoreOptions) (*result, error) {
	if strings.TrimSpace(opts.ManifestPath) == "" {
		return nil, fmt.Errorf("restore requires --manifest")
	}
	pod, clientset, crClient, namespace, err := loadRunContext(opts.ManifestPath, opts.Namespace, opts.KubeContext)
	if err != nil {
		return nil, err
	}
	getSnapshot := func(name string) (*snapshotv1alpha1.PodSnapshot, error) {
		snapshot := &snapshotv1alpha1.PodSnapshot{}
		if err := crClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, snapshot); err != nil {
			return nil, fmt.Errorf("get PodSnapshot %s/%s: %w", namespace, name, err)
		}
		return snapshot, nil
	}
	restorePod, snapshotNames, err := requestedRestorePod(pod, namespace, strings.TrimSpace(opts.SnapshotName), opts.SeccompProfile, getSnapshot)
	if err != nil {
		return nil, err
	}
	restorePod, err = clientset.CoreV1().Pods(namespace).Create(ctx, restorePod, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("restore pod %s/%s already exists", namespace, pod.Name)
	}
	if err != nil {
		return nil, err
	}
	return &result{
		Name:        restorePod.Name,
		Namespace:   namespace,
		PodSnapshot: strings.Join(snapshotNames, ","),
		RestorePod:  restorePod.Name,
		Status:      "requested",
	}, nil
}

// requestedRestorePod shapes the manifest's Pod for the restore it asks for,
// from the PodSnapshot named by --snapshot, or from one PodSnapshot per
// destination container named by the manifest's restore-from-map annotation. It
// also returns the PodSnapshots' names. getSnapshot reads a PodSnapshot in the
// restore namespace, so each one is checked before the Pod is created.
func requestedRestorePod(
	pod *corev1.Pod,
	namespace, snapshotName, seccompProfile string,
	getSnapshot func(name string) (*snapshotv1alpha1.PodSnapshot, error),
) (*corev1.Pod, []string, error) {
	mappings, err := podcontract.SnapshotMappingsFromAnnotations(pod.Annotations)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case mappings != nil && snapshotName != "":
		return nil, nil, fmt.Errorf("--snapshot cannot be combined with %s in the manifest", podcontract.RestoreFromMapAnnotation)
	case mappings == nil && snapshotName == "":
		return nil, nil, fmt.Errorf("--snapshot is required unless the manifest sets %s", podcontract.RestoreFromMapAnnotation)
	case mappings == nil:
		container, err := checkpointedContainer(snapshotName, getSnapshot)
		if err != nil {
			return nil, nil, err
		}
		restorePod, err := buildRestorePod(pod, namespace, snapshotName, container, seccompProfile)
		return restorePod, []string{snapshotName}, err
	}
	var names []string
	for _, mapping := range mappings {
		if slices.Contains(names, mapping.SnapshotName) {
			continue
		}
		if _, err := checkpointedContainer(mapping.SnapshotName, getSnapshot); err != nil {
			return nil, nil, err
		}
		names = append(names, mapping.SnapshotName)
	}
	restorePod, err := shapeRestorePod(pod, namespace, podcontract.Request{SnapshotMappings: mappings}, seccompProfile)
	return restorePod, names, err
}

// checkpointedContainer returns the one container the PodSnapshot checkpoints.
func checkpointedContainer(name string, getSnapshot func(string) (*snapshotv1alpha1.PodSnapshot, error)) (string, error) {
	snapshot, err := getSnapshot(name)
	if err != nil {
		return "", err
	}
	if snapshot.Spec.Source.PodRef == nil {
		return "", fmt.Errorf(
			"PodSnapshot %s/%s refers to a SharedSnapshot, which snapshotctl restore does not support: "+
				"create the restore Pod with the %s annotation",
			snapshot.Namespace, name, podcontract.RestoreFromAnnotation)
	}
	containers := snapshot.Spec.Source.PodRef.Containers
	if len(containers) != 1 || strings.TrimSpace(containers[0]) == "" {
		return "", fmt.Errorf("PodSnapshot %s/%s must checkpoint exactly one container", snapshot.Namespace, name)
	}
	return containers[0], nil
}

func buildRestorePod(pod *corev1.Pod, namespace, snapshotName, sourceContainer, seccompProfile string) (*corev1.Pod, error) {
	mappings, err := podcontract.ContainerMappingsFromAnnotations(pod.Annotations, sourceContainer)
	if err != nil {
		return nil, err
	}
	return shapeRestorePod(pod, namespace, podcontract.Request{
		SnapshotName:    snapshotName,
		SourceContainer: sourceContainer,
		Mappings:        mappings,
	}, seccompProfile)
}

func shapeRestorePod(pod *corev1.Pod, namespace string, request podcontract.Request, seccompProfile string) (*corev1.Pod, error) {
	candidate := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:         pod.Name,
			GenerateName: pod.GenerateName,
			Namespace:    namespace,
			Labels:       pod.Labels,
			Annotations:  pod.Annotations,
		},
		Spec: *pod.Spec.DeepCopy(),
	}
	candidate.Spec.RestartPolicy = corev1.RestartPolicyNever
	return podcontract.Build(candidate, request, podcontract.Options{
		SeccompProfile:    seccompProfile,
		EnableStartupGate: true,
	})
}
