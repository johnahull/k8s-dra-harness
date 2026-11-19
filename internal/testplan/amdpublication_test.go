package testplan

import (
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const testBDF = "0000:0a:00.0"

func testAMDDevice(name, typ, bdf string) resourcev1.Device {
	return resourcev1.Device{Name: name, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
		"type":    {StringValue: ptr(typ)},
		"pciAddr": {StringValue: ptr(bdf)},
	}}
}

func testSlice(generation int64, devices []resourcev1.Device, counters []resourcev1.CounterSet) resourcev1.ResourceSlice {
	return resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{
		Driver: amdDriver, NodeName: ptr("test-node"),
		Pool:    resourcev1.ResourcePool{Name: "test-node", Generation: generation, ResourceSliceCount: 1},
		Devices: devices, SharedCounters: counters,
	}}
}

func TestDualPublicationUsesOnlyFunctionCounter(t *testing.T) {
	setName, counterName := functionCounterNames(testBDF)
	consumption := []resourcev1.DeviceCounterConsumption{{CounterSet: setName, Counters: map[string]resourcev1.Counter{
		counterName: {Value: resource.MustParse("1")},
	}}}
	compute := testAMDDevice("gpu-0-128", "amdgpu", testBDF)
	delete(compute.Attributes, "pciAddr")
	compute.Attributes["resource.kubernetes.io/pciBusID"] = resourcev1.DeviceAttribute{StringValue: ptr(testBDF)}
	compute.Attributes["deviceID"] = resourcev1.DeviceAttribute{StringValue: ptr("0x74a1")}
	compute.ConsumesCounters = consumption
	compute.Capacity = map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse("16Gi")}}
	vfio := testAMDDevice("gpu-vfio-0000-0a-00-0", "vfio", testBDF)
	vfio.Attributes["isVF"] = resourcev1.DeviceAttribute{BoolValue: ptr(false)}
	vfio.Attributes["deviceID"] = resourcev1.DeviceAttribute{StringValue: ptr("0x74a1")}
	vfio.ConsumesCounters = consumption
	vfio.Capacity = compute.Capacity
	set := resourcev1.CounterSet{Name: setName, Counters: map[string]resourcev1.Counter{counterName: {Value: resource.MustParse("1")}}}
	inventory := &hostInventory{Node: "test-node", Devices: []hostPCIDevice{{BDF: testBDF, DeviceID: "0x74a1", Driver: "amdgpu"}}}
	slice := testSlice(2, []resourcev1.Device{compute, vfio}, []resourcev1.CounterSet{set})
	if err := assertAMDPublication("dual", inventory, []resourcev1.ResourceSlice{slice}); err != nil {
		t.Fatal(err)
	}
	slice.Spec.SharedCounters[0].Counters["vf-slots"] = resourcev1.Counter{Value: resource.MustParse("1")}
	if err := assertAMDPublication("dual", inventory, []resourcev1.ResourceSlice{slice}); err == nil || !strings.Contains(err.Error(), "vf-slots") {
		t.Fatalf("obsolete counter accepted: %v", err)
	}
	delete(slice.Spec.SharedCounters[0].Counters, "vf-slots")
	slice.Spec.Devices[1].Attributes["partitionProfile"] = resourcev1.DeviceAttribute{StringValue: ptr("")}
	if err := assertAMDPublication("dual", inventory, []resourcev1.ResourceSlice{slice}); err == nil || !strings.Contains(err.Error(), "partitionProfile") {
		t.Fatalf("VFIO partitionProfile accepted: %v", err)
	}
	delete(slice.Spec.Devices[1].Attributes, "partitionProfile")
	slice.Spec.Devices[1].Attributes["deviceID"] = resourcev1.DeviceAttribute{StringValue: ptr("0xdead")}
	if err := assertAMDPublication("dual", inventory, []resourcev1.ResourceSlice{slice}); err == nil || !strings.Contains(err.Error(), "device IDs") {
		t.Fatalf("wrong VFIO device ID accepted: %v", err)
	}
}

func TestGIMPublicationUsesPerVFHardwareCapacity(t *testing.T) {
	vfio := testAMDDevice("gpu-vfio-0000-0a-02-0", "vfio", "0000:0a:02.0")
	vfio.Attributes["isVF"] = resourcev1.DeviceAttribute{BoolValue: ptr(true)}
	vfio.Capacity = map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
		"memory":       {Value: resource.MustParse("1000")},
		"computeUnits": {Value: resource.MustParse("152")},
		"simdUnits":    {Value: resource.MustParse("608")},
	}
	memory := uint64(2000)
	inventory := &hostInventory{Node: "test-node", Devices: []hostPCIDevice{
		{BDF: testBDF, DeviceID: "0x74a1", Driver: "gim", NumVFs: 2, MemoryBytes: &memory, VFBDFs: []string{"0000:0a:02.0"}},
		{BDF: "0000:0a:02.0", ParentBDF: testBDF, Driver: "vfio-pci", IOMMUGroup: "42"},
	}}
	slice := testSlice(1, []resourcev1.Device{vfio}, nil)
	if err := assertAMDPublication("gim", inventory, []resourcev1.ResourceSlice{slice}); err != nil {
		t.Fatal(err)
	}
	slice.Spec.Devices[0].Capacity["computeUnits"] = resourcev1.DeviceCapacity{Value: resource.MustParse("304")}
	if err := assertAMDPublication("gim", inventory, []resourcev1.ResourceSlice{slice}); err == nil || !strings.Contains(err.Error(), "computeUnits") {
		t.Fatalf("incorrect VF capacity accepted: %v", err)
	}
}

func TestCurrentAMDSlicesIgnoreOldGenerationAndRejectPartial(t *testing.T) {
	old := testSlice(1, []resourcev1.Device{testAMDDevice("old", "amdgpu", testBDF)}, nil)
	newer := testSlice(2, []resourcev1.Device{testAMDDevice("new", "amdgpu", testBDF)}, nil)
	current, err := currentAMDSlices([]resourcev1.ResourceSlice{old, newer}, "test-node")
	if err != nil || len(current) != 1 || current[0].Spec.Pool.Generation != 2 {
		t.Fatalf("current slices = %+v, %v", current, err)
	}
	newer.Spec.Pool.ResourceSliceCount = 2
	if _, err := currentAMDSlices([]resourcev1.ResourceSlice{old, newer}, "test-node"); err == nil {
		t.Fatal("incomplete pool generation accepted")
	}
}

func TestDirectHeldPublishesVFIOOnly(t *testing.T) {
	vfio := testAMDDevice("gpu-vfio-0000-0a-00-0", "vfio", testBDF)
	if err := assertDirectHeld(testBDF, "test-node", []resourcev1.ResourceSlice{testSlice(3, []resourcev1.Device{vfio}, nil)}); err != nil {
		t.Fatal(err)
	}
	compute := testAMDDevice("gpu-0-128", "amdgpu", testBDF)
	if err := assertDirectHeld(testBDF, "test-node", []resourcev1.ResourceSlice{testSlice(3, []resourcev1.Device{vfio, compute}, nil)}); err == nil {
		t.Fatal("compute sibling accepted while direct VFIO claim is held")
	}
}

func TestPreboundPFHasNoCapacityOrCounter(t *testing.T) {
	vfio := testAMDDevice("gpu-vfio-0000-0a-00-0", "vfio", testBDF)
	vfio.Attributes["isVF"] = resourcev1.DeviceAttribute{BoolValue: ptr(false)}
	inventory := &hostInventory{Node: "test-node", Devices: []hostPCIDevice{{BDF: testBDF, Driver: "vfio-pci"}}}
	slice := testSlice(1, []resourcev1.Device{vfio}, nil)
	if err := assertAMDPublication("prebound", inventory, []resourcev1.ResourceSlice{slice}); err != nil {
		t.Fatal(err)
	}
	slice.Spec.Devices[0].Capacity = map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse("16Gi")}}
	if err := assertAMDPublication("prebound", inventory, []resourcev1.ResourceSlice{slice}); err == nil {
		t.Fatal("prebound PF capacity was accepted")
	}
}

func TestAutoPartitionHasMutexWithoutVFIOSibling(t *testing.T) {
	consumption := []resourcev1.DeviceCounterConsumption{{CounterSet: "gpu-0-mutex", Counters: map[string]resourcev1.Counter{
		"partition-mode": {Value: resource.MustParse("1")},
	}}}
	spx := testAMDDevice("gpu-0-spx-nps1", "amdgpu", testBDF)
	spx.Attributes["computePartition"] = resourcev1.DeviceAttribute{StringValue: ptr("spx")}
	spx.Attributes["gpuIndex"] = resourcev1.DeviceAttribute{IntValue: ptr(int64(0))}
	spx.ConsumesCounters = consumption
	cpx := testAMDDevice("gpu-0-cpx-nps1", "amdgpu-partition", testBDF)
	cpx.Attributes["computePartition"] = resourcev1.DeviceAttribute{StringValue: ptr("cpx")}
	cpx.Attributes["gpuIndex"] = resourcev1.DeviceAttribute{IntValue: ptr(int64(0))}
	cpx.ConsumesCounters = consumption
	set := resourcev1.CounterSet{Name: "gpu-0-mutex", Counters: map[string]resourcev1.Counter{"partition-mode": {Value: resource.MustParse("1")}}}
	inventory := &hostInventory{Node: "test-node", Devices: []hostPCIDevice{{BDF: testBDF, Driver: "amdgpu"}}}
	slice := testSlice(1, []resourcev1.Device{spx, cpx}, []resourcev1.CounterSet{set})
	if err := assertAMDPublication("auto", inventory, []resourcev1.ResourceSlice{slice}); err != nil {
		t.Fatal(err)
	}
	slice.Spec.Devices = append(slice.Spec.Devices, testAMDDevice("gpu-vfio-0000-0a-00-0", "vfio", testBDF))
	if err := assertAMDPublication("auto", inventory, []resourcev1.ResourceSlice{slice}); err == nil || !strings.Contains(err.Error(), "VFIO sibling") {
		t.Fatalf("synthetic VFIO sibling was accepted: %v", err)
	}
}
