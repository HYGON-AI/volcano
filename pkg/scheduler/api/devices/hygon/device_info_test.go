/*
Copyright 2026 The Volcano Authors.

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

package vhcu

import (
	"context"
	"errors"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	deviceconfig "volcano.sh/volcano/pkg/scheduler/api/devices/config"
	"volcano.sh/volcano/pkg/scheduler/plugins/util/nodelock"
)

func withResourcePrefix(t *testing.T, prefix string) {
	t.Helper()
	prev := deviceconfig.ResourcePrefix()
	if err := deviceconfig.InitResourcePrefix(prefix); err != nil {
		t.Fatalf("InitResourcePrefix(%q) error = %v", prefix, err)
	}
	ApplyResourcePrefix(prefix)
	t.Cleanup(func() {
		_ = deviceconfig.InitResourcePrefix(prev)
		ApplyResourcePrefix(prev)
	})
}

func newTestHCUPod(name, namespace, countRes, memRes, memQty string) *v1.Pod {
	limits := v1.ResourceList{
		v1.ResourceName(countRes): resource.MustParse("1"),
		v1.ResourceName(memRes):   resource.MustParse(memQty),
	}
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID("uid-" + name),
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name: "main",
					Resources: v1.ResourceRequirements{
						Requests: limits.DeepCopy(),
						Limits:   limits,
					},
				},
			},
		},
	}
}

func newTestHCUDevices(nodeName, uuid, devType string) *HCUDevices {
	return &HCUDevices{
		Name: nodeName,
		Device: map[int]*HCUDevice{
			0: {
				ID:     0,
				Node:   nodeName,
				UUID:   uuid,
				Memory: 1000,
				Cores:  100,
				Number: 4,
				Type:   devType,
				Health: true,
				PodMap: map[string]*HCUUsage{},
			},
		},
	}
}

func TestAllocateHoldsNodeLockUntilRelease(t *testing.T) {
	cases := []struct {
		name     string
		prefix   string
		countRes string
		memRes   string
		uuid     string
		devType  string
		toAlloc  string
	}{
		{
			name:     "hcu prefix",
			prefix:   "hcu",
			countRes: "hygon.com/hcunum",
			memRes:   "hygon.com/hcumem",
			uuid:     "HCU-1",
			devType:  "HCU-K100_AI",
			toAlloc:  "hami.io/hcu-devices-to-allocate",
		},
		{
			name:     "dcu prefix",
			prefix:   "dcu",
			countRes: "hygon.com/dcunum",
			memRes:   "hygon.com/dcumem",
			uuid:     "DCU-1",
			devType:  "DCU-K100_AI",
			toAlloc:  "hami.io/dcu-devices-to-allocate",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withResourcePrefix(t, tc.prefix)
			previous := HygonVHCUEnable
			previousLock := NodeLockEnable
			HygonVHCUEnable = true
			NodeLockEnable = true
			defer func() {
				HygonVHCUEnable = previous
				NodeLockEnable = previousLock
			}()

			const (
				nodeName  = "node-1"
				podName   = "pod-1"
				namespace = "default"
			)

			pod := newTestHCUPod(podName, namespace, tc.countRes, tc.memRes, "100")
			node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
			fakeClient := fake.NewSimpleClientset(node, pod)
			ds := newTestHCUDevices(nodeName, tc.uuid, tc.devType)

			if err := ds.Allocate(fakeClient, pod); err != nil {
				t.Fatalf("Allocate() error = %v", err)
			}

			gotNode, err := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get node: %v", err)
			}
			lockValue, ok := gotNode.Annotations[DeviceName]
			if !ok {
				t.Fatalf("Allocate() did not set node lock %s", DeviceName)
			}
			_, lockNamespace, lockName, err := nodelock.ParseNodeLock(lockValue)
			if err != nil {
				t.Fatalf("parse node lock %q: %v", lockValue, err)
			}
			if lockNamespace != namespace || lockName != podName {
				t.Errorf("node lock owner = %s/%s, want %s/%s", lockNamespace, lockName, namespace, podName)
			}

			gotPod, err := fakeClient.CoreV1().Pods(namespace).Get(context.Background(), podName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get pod: %v", err)
			}
			if gotPod.Annotations[DeviceBindPhase] != "allocating" {
				t.Errorf("bind phase = %q, want allocating", gotPod.Annotations[DeviceBindPhase])
			}
			if gotPod.Annotations[tc.toAlloc] == "" {
				t.Errorf("Allocate() did not write %s annotation", tc.toAlloc)
			}
			if ds.Device[0].UsedNum != 1 || ds.Device[0].UsedMem != 100 {
				t.Errorf("device usage = (UsedNum=%d, UsedMem=%d), want (1, 100)",
					ds.Device[0].UsedNum, ds.Device[0].UsedMem)
			}

			if err := ds.Release(fakeClient, pod); err != nil {
				t.Fatalf("Release() error = %v", err)
			}
			gotNode, err = fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get node after release: %v", err)
			}
			if _, ok := gotNode.Annotations[DeviceName]; ok {
				t.Errorf("Release() did not remove node lock %s", DeviceName)
			}
			if ds.Device[0].UsedNum != 0 || ds.Device[0].UsedMem != 0 {
				t.Errorf("device usage after Release = (UsedNum=%d, UsedMem=%d), want (0, 0)",
					ds.Device[0].UsedNum, ds.Device[0].UsedMem)
			}
			if len(ds.Device[0].PodMap) != 0 {
				t.Errorf("PodMap after Release = %v, want empty", ds.Device[0].PodMap)
			}
		})
	}
}

func TestAllocateBlocksSecondConcurrentPod(t *testing.T) {
	withResourcePrefix(t, "dcu")
	previous := HygonVHCUEnable
	previousLock := NodeLockEnable
	HygonVHCUEnable = true
	NodeLockEnable = true
	defer func() {
		HygonVHCUEnable = previous
		NodeLockEnable = previousLock
	}()

	const (
		nodeName  = "node-1"
		namespace = "default"
	)

	pod1 := newTestHCUPod("pod-1", namespace, "hygon.com/dcunum", "hygon.com/dcumem", "100")
	pod2 := newTestHCUPod("pod-2", namespace, "hygon.com/dcunum", "hygon.com/dcumem", "200")
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
	fakeClient := fake.NewSimpleClientset(node, pod1, pod2)
	ds := newTestHCUDevices(nodeName, "DCU-1", "DCU-K100_AI")

	if err := ds.Allocate(fakeClient, pod1); err != nil {
		t.Fatalf("pod1 Allocate() error = %v", err)
	}

	err := ds.Allocate(fakeClient, pod2)
	if err == nil {
		t.Fatal("expected pod2 Allocate() to fail while pod1 holds node lock")
	}
	if !strings.Contains(err.Error(), "locked") {
		t.Errorf("pod2 Allocate() error = %v, want lock contention error", err)
	}

	gotNode, err := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	_, lockNamespace, lockName, err := nodelock.ParseNodeLock(gotNode.Annotations[DeviceName])
	if err != nil {
		t.Fatalf("parse node lock: %v", err)
	}
	if lockNamespace != namespace || lockName != "pod-1" {
		t.Errorf("node lock owner = %s/%s, want %s/pod-1", lockNamespace, lockName, namespace)
	}
	if ds.Device[0].UsedNum != 1 || ds.Device[0].UsedMem != 100 {
		t.Errorf("device usage = (UsedNum=%d, UsedMem=%d), want (1, 100)",
			ds.Device[0].UsedNum, ds.Device[0].UsedMem)
	}
}

func TestAllocateReleasesLockAndKeepsUsageOnPatchFailure(t *testing.T) {
	withResourcePrefix(t, "dcu")
	previous := HygonVHCUEnable
	previousLock := NodeLockEnable
	HygonVHCUEnable = true
	NodeLockEnable = true
	defer func() {
		HygonVHCUEnable = previous
		NodeLockEnable = previousLock
	}()

	const (
		nodeName  = "node-1"
		podName   = "pod-1"
		namespace = "default"
	)

	pod := newTestHCUPod(podName, namespace, "hygon.com/dcunum", "hygon.com/dcumem", "100")
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
	fakeClient := fake.NewSimpleClientset(node, pod)
	fakeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("injected patch error")
	})

	ds := newTestHCUDevices(nodeName, "DCU-1", "DCU-K100_AI")
	if err := ds.Allocate(fakeClient, pod); err == nil {
		t.Fatal("expected Allocate() to fail on injected patch error")
	}

	gotNode, err := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if _, exists := gotNode.Annotations[DeviceName]; exists {
		t.Errorf("node lock %s was not released after patch failure", DeviceName)
	}
	if ds.Device[0].UsedNum != 0 || ds.Device[0].UsedMem != 0 {
		t.Errorf("device usage leaked after patch failure: UsedNum=%d, UsedMem=%d",
			ds.Device[0].UsedNum, ds.Device[0].UsedMem)
	}
	if _, exists := pod.Annotations[AssignedIDsAllocatedAnnotations]; exists {
		t.Errorf("pod annotation %s leaked after patch failure", AssignedIDsAllocatedAnnotations)
	}
}

func TestAllocateSkipsNodeLockWhenDisabled(t *testing.T) {
	withResourcePrefix(t, "dcu")
	previous := HygonVHCUEnable
	previousLock := NodeLockEnable
	HygonVHCUEnable = true
	NodeLockEnable = false
	defer func() {
		HygonVHCUEnable = previous
		NodeLockEnable = previousLock
	}()

	const (
		nodeName  = "node-1"
		namespace = "default"
	)

	pod1 := newTestHCUPod("pod-1", namespace, "hygon.com/dcunum", "hygon.com/dcumem", "100")
	pod2 := newTestHCUPod("pod-2", namespace, "hygon.com/dcunum", "hygon.com/dcumem", "200")
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
	fakeClient := fake.NewSimpleClientset(node, pod1, pod2)
	ds := newTestHCUDevices(nodeName, "DCU-1", "DCU-K100_AI")

	if err := ds.Allocate(fakeClient, pod1); err != nil {
		t.Fatalf("pod1 Allocate() error = %v", err)
	}
	if err := ds.Allocate(fakeClient, pod2); err != nil {
		t.Fatalf("pod2 Allocate() error = %v", err)
	}

	gotNode, err := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if _, exists := gotNode.Annotations[DeviceName]; exists {
		t.Errorf("unexpected node lock %s when NodeLockEnable is false", DeviceName)
	}
	if ds.Device[0].UsedNum != 2 || ds.Device[0].UsedMem != 300 {
		t.Errorf("device usage = (UsedNum=%d, UsedMem=%d), want (2, 300)",
			ds.Device[0].UsedNum, ds.Device[0].UsedMem)
	}

	if err := ds.Release(fakeClient, pod1); err != nil {
		t.Fatalf("pod1 Release() error = %v", err)
	}
	if ds.Device[0].UsedNum != 1 || ds.Device[0].UsedMem != 200 {
		t.Errorf("device usage after Release = (UsedNum=%d, UsedMem=%d), want (1, 200)",
			ds.Device[0].UsedNum, ds.Device[0].UsedMem)
	}
}
