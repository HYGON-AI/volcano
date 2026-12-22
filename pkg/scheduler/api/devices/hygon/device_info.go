// Copyright (c) 2026 Hygon Information Technology Co., Ltd.
// SPDX-License-Identifier: Apache-2.0

package vhcu

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"volcano.sh/volcano/pkg/scheduler/api/devices"
	deviceconfig "volcano.sh/volcano/pkg/scheduler/api/devices/config"
	"volcano.sh/volcano/pkg/scheduler/plugins/util/nodelock"
)

type HCUUsage struct {
	UsedMem  uint
	UsedCore uint
}

// HCUDevice include HCU id, memory and the pods that are sharing it.
type HCUDevice struct {
	// GPU ID
	ID int
	// Node this HCU Device belongs
	Node string
	// HCU Unique ID
	UUID string
	// The resource usage by pods that are sharing this HCU
	PodMap map[string]*HCUUsage
	// memory per card
	Memory uint
	// max sharing number
	Number uint
	// max core number
	Cores uint
	// type of this number
	Type string
	// Health condition of this HCU
	Health bool
	// number of allocated
	UsedNum uint
	// number of device memory allocated
	UsedMem uint
	// number of core used
	UsedCore uint
}

type HCUDevices struct {
	Name string
	// We cache score in filter step according to schedulePolicy, to avoid recalculating in score
	Score float64

	Device map[int]*HCUDevice
}

func NewHCUDevices(name string, node *v1.Node) *HCUDevices {
	if node == nil {
		return nil
	}
	annos, ok := node.Annotations[deviceconfig.HygonVHCURegister]
	if !ok {
		return nil
	}
	handshake, handshakeOK := node.Annotations[deviceconfig.HygonVHCUHandshake]
	nodedevices := decodeNodeDevices(name, annos)
	if (nodedevices == nil) || len(nodedevices.Device) == 0 {
		return nil
	}

	for _, val := range nodedevices.Device {
		klog.V(3).InfoS("Hygon Device registered name", "name", nodedevices.Name, "val", *val)
		ResetDeviceMetrics(val.UUID, node.Name, float64(val.Memory))
	}

	// Older device plugin versions do not maintain the handshake annotation; in
	// that case the register annotation is used directly so HCU scheduling still works.
	if !handshakeOK {
		klog.V(4).Infof("node %s has no HCU handshake annotation, using register annotation directly", node.Name)
		return nodedevices
	}
	// We have to handshake here in order to avoid time-inconsistency between scheduler and nodes
	if strings.Contains(handshake, "Requesting") {
		parts := strings.Split(handshake, "_")
		if len(parts) > 1 {
			formertime, err := time.Parse("2006.01.02 15:04:05", parts[1])
			if err == nil && time.Now().After(formertime.Add(time.Second*60)) {
				// The device plugin did not answer the handshake in 60s. Keep the
				// devices and re-request instead of dropping them.
				klog.V(3).Infof("node %v device handshake %s not answered in 60s, keeping devices and re-requesting", node.Name, handshake)
				tmppat := make(map[string]string)
				tmppat[deviceconfig.HygonVHCUHandshake] = "Requesting_" + time.Now().Format("2006.01.02 15:04:05")
				patchNodeAnnotations(node, tmppat)
			}
		}
	} else if strings.Contains(handshake, "Deleted") {
		return nil
	} else {
		tmppat := make(map[string]string)
		tmppat[deviceconfig.HygonVHCUHandshake] = "Requesting_" + time.Now().Format("2006.01.02 15:04:05")
		patchNodeAnnotations(node, tmppat)
	}
	return nodedevices
}

func (ds *HCUDevices) ScoreNode(pod *v1.Pod, schedulePolicy string) float64 {
	if ds == nil {
		return 0
	}
	/* TODO: we need a base score to be campatable with preemption, it means a node without evicting a task has
	   a higher score than those needs to evict a task */

	// Use cached stored in filter state in order to avoid recalculating.
	return ds.Score
}

func (ds *HCUDevices) GetIgnoredDevices() []string {
	return []string{}
}

func (ds *HCUDevices) AddQueueResource(pod *v1.Pod) map[string]float64 {
	if ds == nil {
		return map[string]float64{}
	}
	klog.V(5).InfoS("AddQueueResource", "Name", pod.Name)
	res := map[string]float64{}
	ids, ok := pod.Annotations[AssignedIDsAllocatedAnnotations]
	if !ok {
		klog.Errorf("pod %s has no annotation %s", pod.Name, AssignedIDsAllocatedAnnotations)
		return res
	}
	podDev := decodePodDevices(ids)
	for _, val := range podDev {
		for _, deviceused := range val {
			if ds.findDeviceIndex(deviceused.UUID) < 0 {
				continue
			}
			res[getConfig().ResourceMemoryName] += float64(deviceused.Usedmem * 1000)
			res[getConfig().ResourceCoreName] += float64(deviceused.Usedcores * 1000)
		}
	}
	klog.V(4).InfoS("AddQueueResource", "Name=", pod.Name, "res=", res)
	return res
}

// AddResource adds the pod to GPU pool if it is assigned
func (ds *HCUDevices) AddResource(pod *v1.Pod) {
	if ds == nil {
		return
	}

	ds.addResource(pod.Annotations, pod)
}

func (ds *HCUDevices) addResource(annotations map[string]string, pod *v1.Pod) {
	if pod == nil || annotations == nil {
		return
	}
	ids, ok := annotations[AssignedIDsAllocatedAnnotations]
	if !ok {
		klog.Errorf("pod %s has no annotation %s", pod.Name, AssignedIDsAllocatedAnnotations)
		return
	}
	// Session rebuild and Allocate share this commit so UsedNum/UsedMem/UsedCore
	// are recorded once per pod. A second call for the same pod is a no-op.
	ds.commitPodDevices(pod, decodePodDevices(ids))
}

// commitPodDevices records pod usage on each selected card exactly once.
// Containers of the same pod that land on one card share a single UsedNum slot;
// their memory and cores are summed. Calling it again for the same pod does not
// add the usage a second time.
func (ds *HCUDevices) commitPodDevices(pod *v1.Pod, podDevs []ContainerDevices) {
	if ds == nil || pod == nil {
		return
	}
	podUID := string(pod.UID)
	totals := make(map[int]HCUUsage)
	order := make([]int, 0)
	for _, ctr := range podDevs {
		for _, used := range ctr {
			idx := ds.findDeviceIndex(used.UUID)
			if idx < 0 {
				klog.Errorf("pod %s device %s is not on node %s", pod.Name, used.UUID, ds.Name)
				continue
			}
			cur, seen := totals[idx]
			if !seen {
				order = append(order, idx)
			}
			cur.UsedMem += used.Usedmem
			cur.UsedCore += used.Usedcores
			totals[idx] = cur
		}
	}
	for _, idx := range order {
		card := ds.Device[idx]
		if card == nil {
			continue
		}
		add := totals[idx]
		if card.PodMap == nil {
			card.PodMap = map[string]*HCUUsage{}
		}
		if existing := card.PodMap[podUID]; existing != nil {
			klog.V(4).Infof("pod %s already committed on device %s, skip", pod.Name, card.UUID)
			continue
		}
		card.PodMap[podUID] = &HCUUsage{UsedMem: add.UsedMem, UsedCore: add.UsedCore}
		card.UsedNum++
		card.UsedMem += add.UsedMem
		card.UsedCore += add.UsedCore
		ds.AddPodMetrics(idx, podUID, pod.Name)
	}
}

// releasePodDevices drops the usage commitPodDevices recorded for this pod.
// A pod that is not in PodMap (already released, or never committed) is skipped,
// so RemoveTask and Release can both call it.
func (ds *HCUDevices) releasePodDevices(pod *v1.Pod, podDevs []ContainerDevices) {
	if ds == nil || pod == nil {
		return
	}
	podUID := string(pod.UID)
	seen := make(map[int]struct{})
	for _, ctr := range podDevs {
		for _, used := range ctr {
			idx := ds.findDeviceIndex(used.UUID)
			if idx < 0 {
				continue
			}
			if _, ok := seen[idx]; ok {
				continue
			}
			seen[idx] = struct{}{}
			card := ds.Device[idx]
			if card == nil || card.PodMap == nil {
				continue
			}
			usage := card.PodMap[podUID]
			if usage == nil {
				continue
			}
			if card.UsedNum > 0 {
				card.UsedNum--
			}
			card.UsedMem = subUint(card.UsedMem, usage.UsedMem)
			card.UsedCore = subUint(card.UsedCore, usage.UsedCore)
			delete(card.PodMap, podUID)
			ds.SubPodMetrics(idx, podUID, pod.Name)
		}
	}
}

func (ds *HCUDevices) findDeviceIndex(uuid string) int {
	// Exact match. Contains would treat "HCU-1" as a hit for annotation "HCU-10".
	for idx, card := range ds.Device {
		if card != nil && card.UUID != "" && card.UUID == uuid {
			return idx
		}
	}
	return -1
}

func subUint(cur, delta uint) uint {
	if cur < delta {
		return 0
	}
	return cur - delta
}

// SubResource frees the HCU held by the pod.
func (ds *HCUDevices) SubResource(pod *v1.Pod) {
	if ds == nil || pod == nil || pod.Annotations == nil {
		return
	}
	ids, ok := pod.Annotations[AssignedIDsAllocatedAnnotations]
	if !ok {
		return
	}
	ds.releasePodDevices(pod, decodePodDevices(ids))
}

// DeepCopy returns a deep copy of HCUDevices for use in dry-run simulation.
func (ds *HCUDevices) DeepCopy() interface{} {
	if ds == nil {
		return nil
	}
	cp := &HCUDevices{
		Name:   ds.Name,
		Score:  ds.Score,
		Device: make(map[int]*HCUDevice, len(ds.Device)),
	}
	for id, dev := range ds.Device {
		if dev == nil {
			continue
		}
		newDev := &HCUDevice{
			ID:       dev.ID,
			Node:     dev.Node,
			UUID:     dev.UUID,
			Memory:   dev.Memory,
			Number:   dev.Number,
			Cores:    dev.Cores,
			Type:     dev.Type,
			Health:   dev.Health,
			UsedNum:  dev.UsedNum,
			UsedMem:  dev.UsedMem,
			UsedCore: dev.UsedCore,
			PodMap:   make(map[string]*HCUUsage, len(dev.PodMap)),
		}
		for uid, usage := range dev.PodMap {
			u := *usage
			newDev.PodMap[uid] = &u
		}
		cp.Device[id] = newDev
	}
	return cp
}

func (ds *HCUDevices) HasDeviceRequest(pod *v1.Pod) bool {
	return PodRequestsHCU(pod)
}

func (ds *HCUDevices) Release(kubeClient kubernetes.Interface, pod *v1.Pod) error {
	if ds == nil || pod == nil {
		return nil
	}

	var releaseErr error
	if pod.Annotations != nil {
		// Release is required for rollback paths (e.g. UnPipeline) where NodeInfo
		// does not invoke subResource for Pipelined tasks.
		ds.SubResource(pod)

		if pod.Annotations[DeviceBindPhase] != "success" {
			keys := []string{
				AssignedNodeAnnotations,
				AssignedIDsToAllocateAnnotations,
				AssignedIDsAllocatedAnnotations,
				AssignedTimeAnnotations,
				BindTimeAnnotations,
				DeviceBindPhase,
			}
			if err := devices.RemovePodAnnotations(kubeClient, pod, keys); err != nil {
				releaseErr = err
			} else {
				for _, k := range keys {
					delete(pod.Annotations, k)
				}
			}
		}
	}

	if HygonVHCUEnable && NodeLockEnable && kubeClient != nil {
		nodelock.UseClient(kubeClient)
		if err := nodelock.ReleaseNodeLockForPod(ds.Name, DeviceName, pod); err != nil {
			if releaseErr != nil {
				klog.ErrorS(err, "Failed to release vhcu node lock during rollback",
					"pod", pod.Name, "node", ds.Name)
			} else {
				releaseErr = err
			}
		}
	}
	return releaseErr
}

func (ds *HCUDevices) FilterNode(pod *v1.Pod, schedulePolicy string) (int, string, error) {
	if HygonVHCUEnable {
		klog.V(4).Infoln("hami-vhcu DeviceSharing starts filtering pods", pod.Name)
		fit, _, score, err := checkNodeHCUSharingPredicateAndScore(pod, ds, true, schedulePolicy)
		klog.V(5).Infof("schedulePolicy:%s , FilterNode-ds: %+v , score: %+v", schedulePolicy, ds, score)

		if err != nil || !fit {
			klog.ErrorS(err, "Failed to fitler node to vhcu task", "pod", pod.Name)
			return devices.Unschedulable, "hami-vhcu DeviceSharing error", err
		}
		ds.Score = score
		klog.V(4).Infoln("hami-vhcu DeviceSharing successfully filters pods")
	}
	return devices.Success, "", nil
}

func (ds *HCUDevices) Allocate(kubeClient kubernetes.Interface, pod *v1.Pod) error {
	if HygonVHCUEnable {
		if pod.Annotations != nil {
			if _, ok := pod.Annotations[AssignedIDsAllocatedAnnotations]; ok {
				klog.V(4).Infof("Pod %s already allocated (in-memory), skip", pod.Name)
				return nil
			}
		}
		updatedPod, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		_, ok := updatedPod.Annotations[AssignedIDsAllocatedAnnotations]
		if ok {
			klog.V(4).Infof("Pod %s already allocated, skip", pod.Name)
			return nil
		}
		klog.V(4).Infoln("hami-vhcu DeviceSharing:Into AllocateToPod", pod.Name)
		// Trial on a snapshot. The real ledger is updated once, below, so a
		// successful fit is not counted twice.
		fit, selected, score, err := checkNodeHCUSharingPredicateAndScore(pod, ds, true, SchedulePolicyArgument)
		klog.V(5).Infof("schedulePolicy:%s , Allocate-ds: %+v , devices: %+v , score: %+v", SchedulePolicyArgument, ds, selected, score)
		if err != nil || !fit {
			klog.ErrorS(err, "Failed to allocate vhcu task", "pod", pod.Name)
			if err == nil {
				return errors.Errorf("failed to allocate vhcu task %s on node %s", pod.Name, ds.Name)
			}
			return err
		}
		var lockValue string
		if NodeLockEnable {
			// The HCU/DCU device-plugin cannot see which pod kubelet is allocating for
			// (Allocate only carries device IDs). It reads hami.io/mutex.lock to
			// identify the pod, and without the lock it falls back to scanning Pending
			// pods with bind-phase=allocating on the node. Hold this lock until the
			// device-plugin finishes the allocation; otherwise two pods allocated in
			// the same window can consume each other's requests.
			nodelock.UseClient(kubeClient)
			lockValue = nodelock.GenerateNodeLockKeyByPod(pod)
			if err := nodelock.LockHCUNode(ds.Name, DeviceName, lockValue); err != nil {
				return errors.Errorf("node %s locked for %s hami-vhcu lockname %s", ds.Name, pod.Name, err.Error())
			}
		}

		annotations := make(map[string]string)
		annotations[AssignedNodeAnnotations] = ds.Name
		annotations[AssignedTimeAnnotations] = strconv.FormatInt(time.Now().Unix(), 10)
		podDevicesAnnotations := encodePodDevices(selected)
		annotations[AssignedIDsToAllocateAnnotations] = podDevicesAnnotations
		annotations[AssignedIDsAllocatedAnnotations] = podDevicesAnnotations

		annotations[DeviceBindPhase] = "allocating"
		annotations[BindTimeAnnotations] = strconv.FormatInt(time.Now().Unix(), 10)
		err = patchPodAnnotations(kubeClient, pod, annotations)
		if err != nil {
			if NodeLockEnable {
				if releaseErr := nodelock.ReleaseHCUNodeLock(ds.Name, DeviceName, lockValue); releaseErr != nil {
					klog.ErrorS(releaseErr, "Failed to release vhcu node lock after patch failure",
						"pod", pod.Name, "node", ds.Name)
				}
			}
			return err
		}
		// UnPipeline -> Deallocate -> Release reads this same pod object.
		// The apiserver patch alone is not visible to that rollback.
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		for k, v := range annotations {
			pod.Annotations[k] = v
		}
		ds.commitPodDevices(pod, selected)
		klog.V(3).Infoln("DeviceSharing:Allocate Success")
	}
	return nil
}

func (ds *HCUDevices) TryAddPod(device *HCUDevice, reqmem uint, reqcores uint) (bool, string) {
	if device.UsedNum+1 <= device.Number && device.UsedCore+reqcores <= device.Cores && device.UsedMem+reqmem <= device.Memory {
		device.UsedNum++
		device.UsedMem += reqmem
		device.UsedCore += reqcores
		return true, device.UUID
	}
	return false, device.UUID
}
