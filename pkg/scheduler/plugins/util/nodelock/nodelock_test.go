/*
Copyright 2024 The Volcano Authors.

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

package nodelock

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func TestLockNode(t *testing.T) {
	var (
		nodeName = "test-node"
		lockName = "test-node-lock"
	)

	tests := []struct {
		name      string
		expectErr error
		node      *v1.Node
	}{
		{
			name:      "lock node success",
			expectErr: nil,
			node: buildNode(nodeName,
				map[string]string{lockName: time.Now().Add(-time.Minute * 20).Format(time.RFC3339)}),
		},
		{
			name:      "lock node failed",
			expectErr: fmt.Errorf("node %s has been locked within 5 minutes", nodeName),
			node: buildNode(nodeName,
				map[string]string{lockName: time.Now().Add(time.Minute * 20).Format(time.RFC3339)}),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewSimpleClientset(tc.node)
			_ = UseClient(fakeClient)
			gotErr := LockNode(nodeName, lockName)
			if !reflect.DeepEqual(tc.expectErr, gotErr) {
				t.Errorf("LockNode error: (+got: %T/-want: %T)", gotErr, tc.expectErr)
			}
		})
	}
}

// buildNode builts node
func buildNode(name string, annotations map[string]string) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: annotations,
		},
	}
}

func buildPod(name string, phase v1.PodPhase, annotations map[string]string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "default",
			Annotations: annotations,
		},
		Status: v1.PodStatus{
			Phase: phase,
		},
	}
}

func TestParseNodeLock(t *testing.T) {
	lockTime := time.Now().UTC().Truncate(time.Second)

	parsedTime, namespace, name, err := ParseNodeLock(lockTime.Format(time.RFC3339) + ",default,pod-a")
	if err != nil {
		t.Fatalf("ParseNodeLock() error = %v", err)
	}
	if !parsedTime.Equal(lockTime) || namespace != "default" || name != "pod-a" {
		t.Errorf("ParseNodeLock() = (%v, %q, %q), want (%v, %q, %q)",
			parsedTime, namespace, name, lockTime, "default", "pod-a")
	}

	parsedTime, namespace, name, err = ParseNodeLock(lockTime.Format(time.RFC3339))
	if err != nil {
		t.Fatalf("ParseNodeLock() legacy error = %v", err)
	}
	if !parsedTime.Equal(lockTime) || namespace != "" || name != "" {
		t.Errorf("ParseNodeLock() legacy = (%v, %q, %q), want (%v, %q, %q)",
			parsedTime, namespace, name, lockTime, "", "")
	}

	if _, _, _, err := ParseNodeLock("not-a-lock"); err == nil {
		t.Error("ParseNodeLock() expected error for malformed value")
	}
	for _, bad := range []string{
		lockTime.Format(time.RFC3339) + ",default,",
		lockTime.Format(time.RFC3339) + ",,pod-a",
	} {
		if _, _, _, err := ParseNodeLock(bad); err == nil {
			t.Errorf("ParseNodeLock(%q) expected error for incomplete value", bad)
		}
	}
}

func TestLockHCUNode(t *testing.T) {
	const (
		nodeName = "test-node"
		lockName = "hami.io/mutex.lock"
	)

	pendingPodA := buildPod("pod-a", v1.PodPending, map[string]string{"hami.io/bind-phase": "allocating"})
	runningPodA := buildPod("pod-a", v1.PodRunning, map[string]string{"hami.io/bind-phase": "allocating"})
	finishedPodA := buildPod("pod-a", v1.PodPending, map[string]string{"hami.io/bind-phase": "success"})
	podB := buildPod("pod-b", v1.PodPending, map[string]string{"hami.io/bind-phase": "allocating"})

	tests := []struct {
		name      string
		node      *v1.Node
		pods      []runtime.Object
		pod       *v1.Pod
		wantErr   bool
		wantOwner string
	}{
		{
			name:      "lock empty node",
			node:      buildNode(nodeName, nil),
			pod:       podB,
			wantOwner: "pod-b",
		},
		{
			name:      "same pod is idempotent",
			node:      buildNode(nodeName, map[string]string{lockName: GenerateNodeLockKeyByPod(pendingPodA)}),
			pods:      []runtime.Object{pendingPodA},
			pod:       pendingPodA,
			wantOwner: "pod-a",
		},
		{
			name:    "live holder blocks another pod",
			node:    buildNode(nodeName, map[string]string{lockName: GenerateNodeLockKeyByPod(pendingPodA)}),
			pods:    []runtime.Object{pendingPodA},
			pod:     podB,
			wantErr: true,
		},
		{
			name:      "running holder is stale",
			node:      buildNode(nodeName, map[string]string{lockName: GenerateNodeLockKeyByPod(runningPodA)}),
			pods:      []runtime.Object{runningPodA},
			pod:       podB,
			wantOwner: "pod-b",
		},
		{
			name:      "finished holder is stale",
			node:      buildNode(nodeName, map[string]string{lockName: GenerateNodeLockKeyByPod(finishedPodA)}),
			pods:      []runtime.Object{finishedPodA},
			pod:       podB,
			wantOwner: "pod-b",
		},
		{
			name: "expired lock is stale",
			node: buildNode(nodeName, map[string]string{
				lockName: time.Now().Add(-10*time.Minute).Format(time.RFC3339) + ",default,pod-a",
			}),
			pods:      []runtime.Object{pendingPodA},
			pod:       podB,
			wantOwner: "pod-b",
		},
		{
			name:      "missing holder is stale",
			node:      buildNode(nodeName, map[string]string{lockName: GenerateNodeLockKeyByPod(pendingPodA)}),
			pod:       podB,
			wantOwner: "pod-b",
		},
		{
			name:      "malformed lock is stale",
			node:      buildNode(nodeName, map[string]string{lockName: "not-a-lock"}),
			pod:       podB,
			wantOwner: "pod-b",
		},
		{
			name:    "legacy bare timestamp lock blocks within timeout",
			node:    buildNode(nodeName, map[string]string{lockName: time.Now().Format(time.RFC3339)}),
			pod:     podB,
			wantErr: true,
		},
		{
			name:      "expired legacy bare timestamp lock is stale",
			node:      buildNode(nodeName, map[string]string{lockName: time.Now().Add(-10 * time.Minute).Format(time.RFC3339)}),
			pod:       podB,
			wantOwner: "pod-b",
		},
		{
			name:      "incomplete three-part lock is stale",
			node:      buildNode(nodeName, map[string]string{lockName: time.Now().Format(time.RFC3339) + ",default,"}),
			pod:       podB,
			wantOwner: "pod-b",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objs := []runtime.Object{tc.node}
			objs = append(objs, tc.pods...)
			fakeClient := fake.NewSimpleClientset(objs...)
			_ = UseClient(fakeClient)

			err := LockHCUNode(nodeName, lockName, GenerateNodeLockKeyByPod(tc.pod))
			if tc.wantErr != (err != nil) {
				t.Fatalf("LockHCUNode() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				node, getErr := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
				if getErr != nil {
					t.Fatalf("get node after lock contention: %v", getErr)
				}
				if got, want := node.Annotations[lockName], tc.node.Annotations[lockName]; got != want {
					t.Errorf("node lock = %q, want unchanged %q", got, want)
				}
				return
			}

			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get node: %v", err)
			}
			_, namespace, name, err := ParseNodeLock(node.Annotations[lockName])
			if err != nil {
				t.Fatalf("parse lock %q: %v", node.Annotations[lockName], err)
			}
			if namespace != tc.pod.Namespace || name != tc.wantOwner {
				t.Errorf("lock owner = %s/%s, want %s/%s", namespace, name, tc.pod.Namespace, tc.wantOwner)
			}
		})
	}
}

func TestReleaseHCUNodeLock(t *testing.T) {
	const (
		nodeName = "test-node"
		lockName = "hami.io/mutex.lock"
	)

	podA := buildPod("pod-a", v1.PodPending, map[string]string{"hami.io/bind-phase": "allocating"})
	podB := buildPod("pod-b", v1.PodPending, map[string]string{"hami.io/bind-phase": "allocating"})
	lockA := GenerateNodeLockKeyByPod(podA)

	tests := []struct {
		name         string
		node         *v1.Node
		releaseValue string
		wantExists   bool
	}{
		{
			name:         "release matching pod",
			node:         buildNode(nodeName, map[string]string{lockName: lockA}),
			releaseValue: lockA,
			wantExists:   false,
		},
		{
			name:         "do not release another pod lock",
			node:         buildNode(nodeName, map[string]string{lockName: lockA}),
			releaseValue: GenerateNodeLockKeyByPod(podB),
			wantExists:   true,
		},
		{
			name:         "release when lock is absent",
			node:         buildNode(nodeName, nil),
			releaseValue: lockA,
			wantExists:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewSimpleClientset(tc.node)
			_ = UseClient(fakeClient)

			if err := ReleaseHCUNodeLock(nodeName, lockName, tc.releaseValue); err != nil {
				t.Fatalf("ReleaseHCUNodeLock() error = %v", err)
			}

			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get node: %v", err)
			}
			_, exists := node.Annotations[lockName]
			if exists != tc.wantExists {
				t.Errorf("lock exists = %v, want %v", exists, tc.wantExists)
			}
		})
	}

	t.Run("release by pod", func(t *testing.T) {
		fakeClient := fake.NewSimpleClientset(buildNode(nodeName, map[string]string{lockName: lockA}))
		_ = UseClient(fakeClient)

		if err := ReleaseNodeLockForPod(nodeName, lockName, podA); err != nil {
			t.Fatalf("ReleaseNodeLockForPod() error = %v", err)
		}
		node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get node: %v", err)
		}
		if _, exists := node.Annotations[lockName]; exists {
			t.Error("ReleaseNodeLockForPod() did not remove the lock")
		}
	})
}
