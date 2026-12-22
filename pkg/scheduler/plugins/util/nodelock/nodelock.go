/*
Copyright 2022 The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Copyright (c) 2026 Hygon Information Technology Co., Ltd.
// SPDX-License-Identifier: Apache-2.0
// Modified by Hygon Information Technology Co., Ltd., 2026.

package nodelock

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

const (
	MaxLockRetry = 5
	NodeLockSep  = ","

	// hcuNodeLockTimeout is the maximum time a HAMi-compatible node lock may
	// stay on a node without being released by its holder.
	hcuNodeLockTimeout = 5 * time.Minute

	// bindPhaseAnnotation is the HAMi annotation that records whether the
	// device-plugin finished allocating the pod.
	bindPhaseAnnotation = "hami.io/bind-phase"
	bindPhaseSuccess    = "success"
	bindPhaseFailed     = "failed"
)

var kubeClient kubernetes.Interface

func GetClient() kubernetes.Interface {
	return kubeClient
}

// NewClient connects to an API server
func NewClient() (kubernetes.Interface, error) {
	kubeConfig := os.Getenv("KUBECONFIG")
	if kubeConfig == "" {
		kubeConfig = filepath.Join(os.Getenv("HOME"), ".kube", "config")
	}
	config, err := rest.InClusterConfig()
	if err != nil {
		config, err = clientcmd.BuildConfigFromFlags("", kubeConfig)
		if err != nil {
			return nil, err
		}
	}
	client, err := kubernetes.NewForConfig(config)
	kubeClient = client
	return client, err
}

// UseClient uses an existing client
func UseClient(client kubernetes.Interface) error {
	kubeClient = client
	return nil
}

func updateNodeAnnotations(ctx context.Context, node *v1.Node, updateFunc func(annotations map[string]string)) error {
	newNode := node.DeepCopy()
	updateFunc(newNode.ObjectMeta.Annotations)
	nodeName := newNode.Name
	_, err := kubeClient.CoreV1().Nodes().Update(ctx, newNode, metav1.UpdateOptions{})
	for i := 0; i < MaxLockRetry && err != nil; i++ {
		klog.ErrorS(err, "Failed to update node", "node", nodeName, "retry", i)
		time.Sleep(100 * time.Millisecond)
		node, err = kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			klog.ErrorS(err, "Failed to get node when retry to update", "node", nodeName)
			continue
		}
		newNode = node.DeepCopy()
		updateFunc(newNode.ObjectMeta.Annotations)
		_, err = kubeClient.CoreV1().Nodes().Update(ctx, newNode, metav1.UpdateOptions{})
	}
	if err != nil {
		klog.ErrorS(err, "Failed to update node", "node", nodeName)
		return fmt.Errorf("failed to update node %s, exceeded retry count %d", nodeName, MaxLockRetry)
	}
	return nil
}

func setNodeLock(nodeName string, lockName string) error {
	ctx := context.Background()
	node, err := kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if _, ok := node.ObjectMeta.Annotations[lockName]; ok {
		klog.V(3).Infof("node %s is locked", nodeName)
		return fmt.Errorf("node %s is locked", nodeName)
	}
	updateFunc := func(annotations map[string]string) {
		annotations[lockName] = time.Now().Format(time.RFC3339)
	}
	err = updateNodeAnnotations(ctx, node, updateFunc)
	if err != nil {
		return fmt.Errorf("setNodeLock exceeds retry count %d", MaxLockRetry)
	}
	klog.InfoS("Node lock set", "node", nodeName)
	return nil
}

func ReleaseNodeLock(nodeName string, lockName string) error {
	ctx := context.Background()
	node, err := kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if _, ok := node.ObjectMeta.Annotations[lockName]; !ok {
		klog.V(3).InfoS("Node lock not set", "node", nodeName)
		return nil
	}
	updateFunc := func(annotations map[string]string) {
		delete(annotations, lockName)
	}
	err = updateNodeAnnotations(ctx, node, updateFunc)
	if err != nil {
		return fmt.Errorf("releaseNodeLock exceeds retry count %d", MaxLockRetry)
	}
	klog.InfoS("Node lock released", "node", nodeName)
	return nil
}

// LockNode try lock device 'lockName' on node 'nodeName'
func LockNode(nodeName string, lockName string) error {
	ctx := context.Background()
	node, err := kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if _, ok := node.ObjectMeta.Annotations[lockName]; !ok {
		return setNodeLock(nodeName, lockName)
	}
	lockTime, err := time.Parse(time.RFC3339, node.ObjectMeta.Annotations[lockName])
	if err != nil {
		return err
	}
	if time.Since(lockTime) > time.Minute*5 {
		klog.V(3).InfoS("Node lock expired", "node", nodeName, "lockTime", lockTime)
		err = ReleaseNodeLock(nodeName, lockName)
		if err != nil {
			klog.ErrorS(err, "Failed to release node lock", "node", nodeName)
			return err
		}
		return setNodeLock(nodeName, lockName)
	}
	return fmt.Errorf("node %s has been locked within 5 minutes", nodeName)
}

// ParseNodeLock parses a HAMi-compatible node lock value in the form
// "<RFC3339>,<namespace>,<name>". A bare RFC3339 value is accepted for
// backward compatibility and returns an empty namespace and name.
func ParseNodeLock(value string) (lockTime time.Time, namespace, name string, err error) {
	parts := strings.Split(value, NodeLockSep)
	if len(parts) == 1 {
		lockTime, err = time.Parse(time.RFC3339Nano, value)
		return lockTime, "", "", err
	}
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return time.Time{}, "", "", fmt.Errorf("invalid node lock format %q", value)
	}
	lockTime, err = time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", "", err
	}
	return lockTime, parts[1], parts[2], nil
}

// nodeLockHolderIsStale returns true when the pod holding the lock no longer
// needs it. The HCU/DCU device-plugin identifies the pod being allocated only
// through this lock, so it must stay until the plugin finishes allocating the
// holder's container.
func nodeLockHolderIsStale(lockTime time.Time, namespace, name, nodeName string) bool {
	if time.Since(lockTime) > hcuNodeLockTimeout {
		return true
	}
	if namespace == "" || name == "" {
		// Legacy bare-timestamp locks have no pod identity to inspect;
		// preserve the 5-minute timeout window before reclaiming them.
		return false
	}

	ctx := context.Background()
	pod, err := kubeClient.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return true
		}
		klog.ErrorS(err, "Failed to get node lock holder, keep the lock",
			"node", nodeName, "namespace", namespace, "pod", name)
		return false
	}

	switch pod.Status.Phase {
	case v1.PodRunning, v1.PodSucceeded, v1.PodFailed:
		return true
	}
	switch pod.Annotations[bindPhaseAnnotation] {
	case bindPhaseSuccess, bindPhaseFailed:
		return true
	}
	return false
}

// LockHCUNode acquires a HAMi-compatible node lock with a pod-specific lock value.
// The device-plugin reads this lock to identify the pod kubelet is allocating devices
// for; without it the plugin falls back to scanning Pending pods and can serve one
// pod's request to another pod.
func LockHCUNode(nodeName string, lockName string, lockValue string) error {
	if kubeClient == nil {
		return fmt.Errorf("node lock client is not initialized")
	}
	_, namespace, name, err := ParseNodeLock(lockValue)
	if err != nil {
		return fmt.Errorf("invalid node lock value %q: %w", lockValue, err)
	}

	ctx := context.Background()
	for i := 0; i <= MaxLockRetry; i++ {
		node, err := kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			return err
		}

		current, exists := node.Annotations[lockName]
		if exists {
			lockTime, curNamespace, curName, parseErr := ParseNodeLock(current)
			if parseErr == nil && curNamespace != "" && curName != "" && curNamespace == namespace && curName == name {
				return nil
			}
			if parseErr == nil && !nodeLockHolderIsStale(lockTime, curNamespace, curName, nodeName) {
				if curNamespace == "" || curName == "" {
					return fmt.Errorf("node %s has been locked within 5 minutes", nodeName)
				}
				return fmt.Errorf("node %s is locked by pod %s/%s", nodeName, curNamespace, curName)
			}
			if parseErr != nil {
				klog.ErrorS(parseErr, "Invalid node lock, reclaiming", "node", nodeName, "lock", current)
			} else {
				klog.V(3).InfoS("Reclaiming stale node lock",
					"node", nodeName, "namespace", curNamespace, "pod", curName)
			}

			newNode := node.DeepCopy()
			delete(newNode.Annotations, lockName)
			_, err = kubeClient.CoreV1().Nodes().Update(ctx, newNode, metav1.UpdateOptions{})
			if err == nil || apierrors.IsConflict(err) {
				continue
			}
			return err
		}

		newNode := node.DeepCopy()
		if newNode.Annotations == nil {
			newNode.Annotations = make(map[string]string)
		}
		newNode.Annotations[lockName] = lockValue
		_, err = kubeClient.CoreV1().Nodes().Update(ctx, newNode, metav1.UpdateOptions{})
		if err == nil {
			klog.InfoS("Node lock set", "node", nodeName, "namespace", namespace, "pod", name)
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}
	}
	return fmt.Errorf("lock node %s exceeded retry count %d", nodeName, MaxLockRetry)
}

func releaseNodeLock(nodeName, lockName, namespace, name string) error {
	if kubeClient == nil {
		return fmt.Errorf("node lock client is not initialized")
	}
	ctx := context.Background()
	for i := 0; i <= MaxLockRetry; i++ {
		node, err := kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		current, exists := node.Annotations[lockName]
		if !exists {
			return nil
		}
		_, curNamespace, curName, err := ParseNodeLock(current)
		if err != nil || curNamespace == "" || curName == "" || curNamespace != namespace || curName != name {
			klog.V(4).InfoS("Node lock is not held by pod, skip release",
				"node", nodeName, "namespace", namespace, "pod", name)
			return nil
		}

		newNode := node.DeepCopy()
		delete(newNode.Annotations, lockName)
		_, err = kubeClient.CoreV1().Nodes().Update(ctx, newNode, metav1.UpdateOptions{})
		if err == nil {
			klog.InfoS("Node lock released", "node", nodeName, "namespace", namespace, "pod", name)
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}
	}
	return fmt.Errorf("release node %s lock exceeded retry count %d", nodeName, MaxLockRetry)
}

// ReleaseHCUNodeLock releases the HAMi-compatible node lock only when it is
// still held by the pod encoded in lockValue.
func ReleaseHCUNodeLock(nodeName string, lockName string, lockValue string) error {
	_, namespace, name, err := ParseNodeLock(lockValue)
	if err != nil {
		return fmt.Errorf("invalid node lock value %q: %w", lockValue, err)
	}
	return releaseNodeLock(nodeName, lockName, namespace, name)
}

// ReleaseNodeLockForPod releases the node lock only when it is held by pod.
func ReleaseNodeLockForPod(nodeName, lockName string, pod *v1.Pod) error {
	if pod == nil {
		return nil
	}
	return releaseNodeLock(nodeName, lockName, pod.Namespace, pod.Name)
}

// GenerateNodeLockKeyByPod builds a lock value as RFC3339,namespace,name.
func GenerateNodeLockKeyByPod(pods *v1.Pod) string {
	if pods == nil {
		return time.Now().Format(time.RFC3339)
	}
	ns, name := pods.Namespace, pods.Name
	return fmt.Sprintf("%s%s%s%s%s", time.Now().Format(time.RFC3339), NodeLockSep, ns, NodeLockSep, name)
}
