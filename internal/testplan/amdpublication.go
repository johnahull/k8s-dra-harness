package testplan

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	amdDriver        = "gpu.amd.com"
	modeDual         = "dual"
	modeGIM          = "gim"
	modePrebound     = "prebound"
	modeAuto         = "auto"
	deviceTypeVFIO   = "vfio"
	deviceTypeAMDGPU = "amdgpu"
	hostDriverVFIO   = "vfio-pci"
)

type hostInventory struct {
	Node    string          `json:"node"`
	Devices []hostPCIDevice `json:"devices"`
}

type hostPCIDevice struct {
	BDF         string   `json:"bdf"`
	DeviceID    string   `json:"deviceID"`
	Driver      string   `json:"driver"`
	ParentBDF   string   `json:"parentBDF"`
	VFBDFs      []string `json:"vfBDFs"`
	NumVFs      int      `json:"numVFs"`
	MemoryBytes *uint64  `json:"memoryBytes"`
	IOMMUGroup  string   `json:"iommuGroup"`
}

func readHostInventory(path, node string) (*hostInventory, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading host inventory: %w", err)
	}
	var inventory hostInventory
	if err := json.Unmarshal(data, &inventory); err != nil {
		return nil, fmt.Errorf("parsing host inventory: %w", err)
	}
	if inventory.Node != node || len(inventory.Devices) == 0 {
		return nil, fmt.Errorf("host inventory node %q has %d devices; expected %q and at least one device", inventory.Node, len(inventory.Devices), node)
	}
	seen := make(map[string]bool)
	for _, device := range inventory.Devices {
		if device.BDF == "" || seen[device.BDF] || device.NumVFs < 0 {
			return nil, fmt.Errorf("invalid or duplicate host PCI function %q", device.BDF)
		}
		seen[device.BDF] = true
	}
	return &inventory, nil
}

// currentAMDSlices ignores older pool generations that may coexist briefly
// while the kubelet plugin republishes its resources.
func currentAMDSlices(slices []resourcev1.ResourceSlice, node string) ([]resourcev1.ResourceSlice, error) {
	var generation int64
	found := false
	for _, slice := range slices {
		if slice.Spec.Driver != amdDriver || slice.Spec.Pool.Name != node {
			continue
		}
		if slice.Spec.NodeName != nil && *slice.Spec.NodeName != node {
			return nil, fmt.Errorf("AMD pool %s contains a slice for node %s", node, *slice.Spec.NodeName)
		}
		if !found || slice.Spec.Pool.Generation > generation {
			generation = slice.Spec.Pool.Generation
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("no AMD ResourceSlices for node %s", node)
	}
	var current []resourcev1.ResourceSlice
	for _, slice := range slices {
		if slice.Spec.Driver == amdDriver && slice.Spec.Pool.Name == node && slice.Spec.Pool.Generation == generation {
			current = append(current, slice)
		}
	}
	for _, slice := range current {
		if slice.Spec.Pool.ResourceSliceCount != int64(len(current)) {
			return nil, fmt.Errorf("AMD pool %s generation %d is incomplete: %d/%d slices", node, generation, len(current), slice.Spec.Pool.ResourceSliceCount)
		}
	}
	return current, nil
}

func assertAMDPublication(mode string, inventory *hostInventory, slices []resourcev1.ResourceSlice) error {
	current, err := currentAMDSlices(slices, inventory.Node)
	if err != nil {
		return err
	}
	devices := make(map[string]resourcev1.Device)
	byBDF := make(map[string][]resourcev1.Device)
	counters := make(map[string]map[string]resourcev1.Counter)
	for _, slice := range current {
		limit := resourcev1.ResourceSliceMaxDevices
		for _, device := range slice.Spec.Devices {
			if len(device.ConsumesCounters) > 0 || len(device.Taints) > 0 {
				limit = resourcev1.ResourceSliceMaxDevicesWithAdvancedFeatures
			}
		}
		if len(slice.Spec.Devices) > limit || len(slice.Spec.SharedCounters) > resourcev1.ResourceSliceMaxCounterSets {
			return fmt.Errorf("ResourceSlice %s exceeds device/counter limits", slice.Name)
		}
		for _, set := range slice.Spec.SharedCounters {
			if _, exists := counters[set.Name]; exists {
				return fmt.Errorf("duplicate counter set %s", set.Name)
			}
			if _, exists := set.Counters["vf-slots"]; exists {
				return fmt.Errorf("obsolete vf-slots counter in %s", set.Name)
			}
			counters[set.Name] = set.Counters
		}
		for _, device := range slice.Spec.Devices {
			if _, exists := devices[device.Name]; exists {
				return fmt.Errorf("duplicate AMD device %s", device.Name)
			}
			devices[device.Name] = device
			if bdf := deviceBDF(device); bdf != "" {
				byBDF[bdf] = append(byBDF[bdf], device)
			} else if mode != modeAuto {
				return fmt.Errorf("AMD device %s is missing pciAddr", device.Name)
			}
			if deviceString(device, "type") == deviceTypeVFIO && deviceHasAttribute(device, "partitionProfile") {
				return fmt.Errorf("VFIO device %s has inferred partitionProfile", device.Name)
			}
		}
	}
	for _, device := range devices {
		for _, consumption := range device.ConsumesCounters {
			set, exists := counters[consumption.CounterSet]
			if !exists {
				return fmt.Errorf("device %s references missing counter set %s", device.Name, consumption.CounterSet)
			}
			for key, used := range consumption.Counters {
				capacity, exists := set[key]
				if !exists || used.Value.Sign() <= 0 || capacity.Value.Cmp(used.Value) < 0 {
					return fmt.Errorf("device %s has invalid consumption of %s/%s", device.Name, consumption.CounterSet, key)
				}
			}
		}
	}
	switch mode {
	case modeDual:
		return assertDualEntries(inventory, byBDF, counters)
	case modeGIM:
		return assertGIMEntries(inventory, byBDF, counters)
	case modePrebound:
		return assertPreboundEntries(inventory, byBDF, counters)
	case modeAuto:
		return assertAutoEntries(devices, byBDF, counters)
	default:
		return fmt.Errorf("unsupported AMD publication mode %q", mode)
	}
}

func assertAutoEntries(devices map[string]resourcev1.Device, byBDF map[string][]resourcev1.Device, counters map[string]map[string]resourcev1.Counter) error {
	synthetic := 0
	spx := 0
	partition := 0
	for _, device := range devices {
		computeMode := deviceString(device, "computePartition")
		if computeMode == "" {
			continue
		}
		synthetic++
		if computeMode == "spx" && deviceString(device, "type") == deviceTypeAMDGPU {
			spx++
		} else if computeMode != "spx" && deviceString(device, "type") == "amdgpu-partition" {
			partition++
		} else {
			return fmt.Errorf("synthetic device %s has inconsistent type and compute partition", device.Name)
		}
		index := deviceInt(device, "gpuIndex")
		if index == nil {
			return fmt.Errorf("synthetic device %s lacks gpuIndex", device.Name)
		}
		setName := fmt.Sprintf("gpu-%d-mutex", *index)
		set, exists := counters[setName]
		counter, hasCounter := set["partition-mode"]
		if !exists || !hasCounter || counter.Value.Cmp(resource.MustParse("1")) != 0 || len(device.ConsumesCounters) != 1 || !consumesOne(device, setName, "partition-mode") {
			return fmt.Errorf("synthetic device %s has an invalid partition mutex", device.Name)
		}
		for _, sibling := range byBDF[deviceBDF(device)] {
			if deviceString(sibling, "type") == deviceTypeVFIO {
				return fmt.Errorf("synthetic device %s has a VFIO sibling", device.Name)
			}
		}
	}
	if synthetic == 0 || spx == 0 || partition == 0 {
		return fmt.Errorf("auto-partition mode has %d synthetic, %d SPX, %d partition candidates", synthetic, spx, partition)
	}
	return nil
}

func assertDualEntries(inventory *hostInventory, byBDF map[string][]resourcev1.Device, counters map[string]map[string]resourcev1.Counter) error {
	eligible := 0
	for _, host := range inventory.Devices {
		if host.Driver != deviceTypeAMDGPU || host.ParentBDF != "" || host.NumVFs != 0 {
			continue
		}
		eligible++
		entries := byBDF[host.BDF]
		if len(entries) != 2 {
			return fmt.Errorf("PF %s has %d entries; expected compute and VFIO", host.BDF, len(entries))
		}
		var compute, vfio *resourcev1.Device
		for i := range entries {
			switch deviceString(entries[i], "type") {
			case deviceTypeAMDGPU:
				compute = &entries[i]
			case deviceTypeVFIO:
				vfio = &entries[i]
			}
		}
		if compute == nil || vfio == nil || deviceBool(*compute, "isVF") != nil || !boolEquals(*vfio, "isVF", false) {
			return fmt.Errorf("PF %s has incorrect compute/VFIO attributes", host.BDF)
		}
		if host.DeviceID != "" && (deviceString(*compute, "deviceID") != host.DeviceID || deviceString(*vfio, "deviceID") != host.DeviceID) {
			return fmt.Errorf("PF %s compute/VFIO device IDs do not match host ID %s", host.BDF, host.DeviceID)
		}
		if err := assertVFIOName(*vfio, host.BDF); err != nil {
			return err
		}
		if !equalCapacities(compute.Capacity, vfio.Capacity) {
			return fmt.Errorf("PF %s sibling capacities differ", host.BDF)
		}
		setName, counterName := functionCounterNames(host.BDF)
		set, exists := counters[setName]
		counter, hasCounter := set[counterName]
		if !exists || !hasCounter || len(set) != 1 || counter.Value.Cmp(resource.MustParse("1")) != 0 || len(compute.ConsumesCounters) != 1 || len(vfio.ConsumesCounters) != 1 ||
			!consumesOne(*compute, setName, counterName) || !consumesOne(*vfio, setName, counterName) {
			return fmt.Errorf("PF %s has incorrect sibling exclusion counter", host.BDF)
		}
	}
	if eligible == 0 || len(byBDF) != eligible || len(counters) != eligible {
		return fmt.Errorf("dual mode has %d eligible PFs, %d published BDFs, %d counter sets", eligible, len(byBDF), len(counters))
	}
	return nil
}

func assertGIMEntries(inventory *hostInventory, byBDF map[string][]resourcev1.Device, counters map[string]map[string]resourcev1.Counter) error {
	hostByBDF := make(map[string]hostPCIDevice, len(inventory.Devices))
	for _, host := range inventory.Devices {
		hostByBDF[host.BDF] = host
	}
	expected := make(map[string]bool)
	for _, pf := range inventory.Devices {
		if pf.Driver != modeGIM || pf.ParentBDF != "" {
			continue
		}
		if len(byBDF[pf.BDF]) != 0 || pf.NumVFs < len(pf.VFBDFs) {
			return fmt.Errorf("GIM PF %s is advertised or has inconsistent VF count", pf.BDF)
		}
		for _, bdf := range pf.VFBDFs {
			vf, exists := hostByBDF[bdf]
			if !exists || vf.ParentBDF != pf.BDF {
				return fmt.Errorf("GIM VF %s has invalid parent %s", bdf, pf.BDF)
			}
			if vf.Driver != "" && vf.Driver != hostDriverVFIO || vf.IOMMUGroup == "" {
				continue
			}
			expected[bdf] = true
			entries := byBDF[bdf]
			if len(entries) != 1 || deviceString(entries[0], "type") != deviceTypeVFIO || !boolEquals(entries[0], "isVF", true) || len(entries[0].ConsumesCounters) != 0 {
				return fmt.Errorf("GIM VF %s must have one uncountered VFIO entry", bdf)
			}
			if vf.DeviceID != "" && deviceString(entries[0], "deviceID") != vf.DeviceID {
				return fmt.Errorf("GIM VF %s device ID does not match host ID %s", bdf, vf.DeviceID)
			}
			if err := assertVFIOName(entries[0], bdf); err != nil {
				return err
			}
			if err := assertVFCapacity(entries[0], pf); err != nil {
				return fmt.Errorf("GIM VF %s: %w", bdf, err)
			}
		}
	}
	if len(expected) == 0 || len(counters) != 0 {
		return fmt.Errorf("GIM mode has %d eligible VFs and %d shared counter sets", len(expected), len(counters))
	}
	for bdf, entries := range byBDF {
		for _, entry := range entries {
			if deviceString(entry, "type") == deviceTypeVFIO && !expected[bdf] {
				return fmt.Errorf("unexpected VFIO device %s on %s", entry.Name, bdf)
			}
		}
	}
	return nil
}

func assertPreboundEntries(inventory *hostInventory, byBDF map[string][]resourcev1.Device, counters map[string]map[string]resourcev1.Counter) error {
	expected := 0
	for _, host := range inventory.Devices {
		if host.Driver != hostDriverVFIO || host.ParentBDF != "" {
			continue
		}
		entries := byBDF[host.BDF]
		if host.NumVFs > 0 {
			if len(entries) != 0 {
				return fmt.Errorf("prebound PF %s with active VFs is advertised", host.BDF)
			}
			continue
		}
		expected++
		if len(entries) != 1 || deviceString(entries[0], "type") != deviceTypeVFIO || !boolEquals(entries[0], "isVF", false) || len(entries[0].ConsumesCounters) != 0 || len(entries[0].Capacity) != 0 {
			return fmt.Errorf("prebound PF %s must have one capacity-free, uncountered VFIO entry", host.BDF)
		}
		if host.DeviceID != "" && deviceString(entries[0], "deviceID") != host.DeviceID {
			return fmt.Errorf("prebound PF %s device ID does not match host ID %s", host.BDF, host.DeviceID)
		}
		if err := assertVFIOName(entries[0], host.BDF); err != nil {
			return err
		}
	}
	if expected == 0 || len(byBDF) != expected || len(counters) != 0 {
		return fmt.Errorf("prebound mode has %d expected PFs, %d published BDFs, %d counter sets", expected, len(byBDF), len(counters))
	}
	return nil
}

func assertVFCapacity(device resourcev1.Device, pf hostPCIDevice) error {
	if pf.NumVFs <= 0 {
		return fmt.Errorf("PF %s has no active VFs", pf.BDF)
	}
	var cu, simd int64
	switch pf.DeviceID {
	case "0x74a1", "0x74a5":
		cu, simd = 304, 1216
	case "0x75a3":
		cu, simd = 256, 1024
	}
	values := map[string]int64{"computeUnits": cu / int64(pf.NumVFs), "simdUnits": simd / int64(pf.NumVFs), "memory": 0}
	if pf.MemoryBytes != nil {
		values["memory"] = int64(*pf.MemoryBytes / uint64(pf.NumVFs))
	}
	for key, expected := range values {
		actual, present := deviceCapacity(device, key)
		if expected == 0 && present || expected > 0 && (!present || actual != expected) {
			return fmt.Errorf("capacity %s = %d (present=%v), want %d", key, actual, present, expected)
		}
	}
	return nil
}

func assertDirectHeld(bdf, node string, slices []resourcev1.ResourceSlice) error {
	current, err := currentAMDSlices(slices, node)
	if err != nil {
		return err
	}
	setName, _ := functionCounterNames(bdf)
	var entries []resourcev1.Device
	for _, slice := range current {
		for _, set := range slice.Spec.SharedCounters {
			if set.Name == setName {
				return fmt.Errorf("direct VFIO PF %s still has an exclusion counter", bdf)
			}
		}
		for _, device := range slice.Spec.Devices {
			if deviceString(device, "pciAddr") == bdf {
				entries = append(entries, device)
			}
		}
	}
	if len(entries) != 1 || deviceString(entries[0], "type") != deviceTypeVFIO || len(entries[0].ConsumesCounters) != 0 {
		return fmt.Errorf("active direct VFIO PF %s has %d entries; expected one uncountered VFIO entry", bdf, len(entries))
	}
	return assertVFIOName(entries[0], bdf)
}

func deviceString(device resourcev1.Device, name string) string {
	for _, key := range []resourcev1.QualifiedName{resourcev1.QualifiedName(name), resourcev1.QualifiedName(amdDriver + "/" + name)} {
		if attribute, ok := device.Attributes[key]; ok && attribute.StringValue != nil {
			return *attribute.StringValue
		}
	}
	return ""
}

func deviceBDF(device resourcev1.Device) string {
	if bdf := deviceString(device, "pciAddr"); bdf != "" {
		return bdf
	}
	if attribute, ok := device.Attributes["resource.kubernetes.io/pciBusID"]; ok && attribute.StringValue != nil {
		return *attribute.StringValue
	}
	return deviceString(device, "pciBusID")
}

func deviceHasAttribute(device resourcev1.Device, name string) bool {
	for _, key := range []resourcev1.QualifiedName{resourcev1.QualifiedName(name), resourcev1.QualifiedName(amdDriver + "/" + name)} {
		if _, ok := device.Attributes[key]; ok {
			return true
		}
	}
	return false
}

func deviceBool(device resourcev1.Device, name string) *bool {
	for _, key := range []resourcev1.QualifiedName{resourcev1.QualifiedName(name), resourcev1.QualifiedName(amdDriver + "/" + name)} {
		if attribute, ok := device.Attributes[key]; ok {
			return attribute.BoolValue
		}
	}
	return nil
}

func deviceInt(device resourcev1.Device, name string) *int64 {
	for _, key := range []resourcev1.QualifiedName{resourcev1.QualifiedName(name), resourcev1.QualifiedName(amdDriver + "/" + name)} {
		if attribute, ok := device.Attributes[key]; ok {
			return attribute.IntValue
		}
	}
	return nil
}

func boolEquals(device resourcev1.Device, name string, want bool) bool {
	value := deviceBool(device, name)
	return value != nil && *value == want
}

func deviceCapacity(device resourcev1.Device, name string) (int64, bool) {
	for _, key := range []resourcev1.QualifiedName{resourcev1.QualifiedName(name), resourcev1.QualifiedName(amdDriver + "/" + name)} {
		if capacity, ok := device.Capacity[key]; ok {
			return capacity.Value.Value(), true
		}
	}
	return 0, false
}

func equalCapacities(a, b map[resourcev1.QualifiedName]resourcev1.DeviceCapacity) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		other, exists := b[key]
		if !exists || value.Value.Cmp(other.Value) != 0 {
			return false
		}
	}
	return true
}

func assertVFIOName(device resourcev1.Device, bdf string) error {
	want := "gpu-vfio-" + strings.NewReplacer(":", "-", ".", "-").Replace(bdf)
	if device.Name != want {
		return fmt.Errorf("VFIO device for %s is %q, want %q", bdf, device.Name, want)
	}
	return nil
}

func functionCounterNames(bdf string) (string, string) {
	label := strings.NewReplacer(":", "-", ".", "-").Replace(bdf)
	return "pf-" + label + "-counter-set", "fn-" + label
}

func consumesOne(device resourcev1.Device, set, counter string) bool {
	consumption := device.ConsumesCounters[0]
	if consumption.CounterSet != set || len(consumption.Counters) != 1 {
		return false
	}
	value, exists := consumption.Counters[counter]
	return exists && value.Value.Cmp(resource.MustParse("1")) == 0
}
