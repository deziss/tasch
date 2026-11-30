package profiler

import (
	"strconv"
	"strings"
)

// parseNVIDIACSV reads the output of
//
//	nvidia-smi --query-gpu=name,memory.total,memory.free,utilization.gpu --format=csv,noheader,nounits
//
// into an inventory.
//
// It is the shared parser for both the Linux and Windows CSV fallbacks, kept in a build-tag-free
// file so the same parsing is tested once and used on both OSes. It reads the least free memory
// and the busiest device's utilisation into the inventory's aggregates: a requirement written
// against them holds for at least one device and no more than it should.
func parseNVIDIACSV(raw []byte) (GPUInventory, bool) {
	var inv GPUInventory
	freeMB := -1

	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 2 {
			continue
		}
		// The second column is the device's memory, and requiring it to be a number is what
		// separates a driver record from an error message: `nvidia-smi` writes "NVIDIA-SMI has
		// failed because it couldn't communicate with the NVIDIA driver" to stdout on a box where
		// the GPU fell off the bus, which is comma-free prose but not always — and inventing a
		// GPU with 0 MB would attract jobs the node cannot run.
		mem, err := strconv.Atoi(strings.TrimSpace(fields[1]))
		if err != nil || mem <= 0 {
			continue
		}
		name := strings.TrimSpace(fields[0])
		if name == "" {
			continue
		}
		inv.Models = append(inv.Models, name)
		inv.MemoryMB = append(inv.MemoryMB, mem)

		if len(fields) >= 3 {
			if free, err := strconv.Atoi(strings.TrimSpace(fields[2])); err == nil {
				if freeMB < 0 || free < freeMB {
					freeMB = free
				}
			}
		}
		if len(fields) >= 4 {
			if util, err := strconv.Atoi(strings.TrimSpace(fields[3])); err == nil && util > inv.UtilPct {
				inv.UtilPct = util
			}
		}
	}
	if len(inv.Models) == 0 {
		return GPUInventory{}, false
	}
	if freeMB >= 0 {
		inv.FreeMB = freeMB
	}
	return inv, true
}
