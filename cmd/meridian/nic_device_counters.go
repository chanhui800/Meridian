package main

import (
	"encoding/json"
	"errors"
	"strings"
)

// Device readings travel alongside the legacy total only after the Controller
// advertises support. The boot identity does not include the active set: losing
// one device must not invalidate the baselines of every other device.
type nicDeviceCounter struct {
	Name  string `json:"name"`
	Epoch string `json:"epoch"`
	RX    int64  `json:"rx"`
	TX    int64  `json:"tx"`
}

func validateNICCounters(counters []nicDeviceCounter, label string, rx, tx int64) error {
	if len(counters) == 0 {
		return nil
	}
	invalid := errors.New("invalid per-interface NIC counters")
	if len(counters) > maxBillingInterfaces {
		return invalid
	}
	var sumRX, sumTX int64
	names := make([]string, 0, len(counters))
	for i, c := range counters {
		name, err := normalizeNetworkInterfaceName(c.Name)
		if err != nil || name == "" || name != c.Name || name == nicUnavailable || (i > 0 && name <= counters[i-1].Name) ||
			c.Epoch == "" || len(c.Epoch) > 128 || c.RX < 0 || c.TX < 0 {
			return invalid
		}
		sumRX = saturatingAddInt64(sumRX, c.RX)
		sumTX = saturatingAddInt64(sumTX, c.TX)
		names = append(names, c.Name)
	}
	if sumRX != rx || sumTX != tx || strings.Join(names, "+") != label {
		return invalid
	}
	return nil
}

type nicReading struct {
	epoch   string
	rx, tx  int64
	devices []nicDeviceCounter
}

// A selection update takes effect in the report ACK, so the next report may
// still carry the old set. Keep overlapping devices, never the unselected
// bytes. A legacy aggregate has no separable components and cannot be split.
func (r nicReading) selected(label string, selected []string) (nicReading, string, bool) {
	if billingInterfaceMatches(selected, label) {
		return r, label, false
	}
	var filtered nicReading
	var names []string
	for _, dev := range r.devices {
		if billingInterfaceMatches(selected, dev.Name) {
			names = append(names, dev.Name)
			filtered.devices = append(filtered.devices, dev)
			filtered.rx = saturatingAddInt64(filtered.rx, dev.RX)
			filtered.tx = saturatingAddInt64(filtered.tx, dev.TX)
		}
	}
	if len(names) == 0 {
		return nicReading{}, nicUnavailable, true
	}
	// No aggregate epoch describes a subset of the previous report. Device
	// epochs are sufficient, and prevent comparison with an older total.
	return filtered, strings.Join(names,"+"), true
}

func (s nodeLiveNICState) selected(selected []string) (nodeLiveNICState, bool) {
	reading, label, changed := s.reading().selected(s.InterfaceName, selected)
	if label == nicUnavailable {
		return nodeLiveNICState{}, false
	}
	if changed {
		s.InterfaceName, s.CounterEpoch, s.RXBytes, s.TXBytes, s.Counters = label, reading.epoch, reading.rx, reading.tx, reading.devices
		// The original gauge includes other devices. Keep the usable counter
		// baseline, but never display a rate from the larger set.
		s.DownloadBPS, s.UploadBPS, s.RateValid = 0, 0, false
	}
	return s, true
}

func storedNICReading(epoch string, rx, tx int64, encoded string) nicReading {
	r := nicReading{epoch, rx, tx, nil}
	if encoded != "" {
		if err := json.Unmarshal([]byte(encoded), &r.devices); err != nil {
			// A malformed baseline cannot establish an attributable delta.
			return nicReading{}
		}
	}
	return r
}

func encodeNICCounters(counters []nicDeviceCounter) string {
	if len(counters) == 0 {
		return ""
	}
	data, _ := json.Marshal(counters) // only strings and signed integers
	return string(data)
}

func (r nicReading) delta(previous nicReading) (rx, tx int64, comparable bool) {
	if len(r.devices) == 0 || len(previous.devices) == 0 {
		// Legacy reports, Windows aggregate, or the first report during a
		// rolling upgrade. Only identical aggregate epochs are comparable.
		if r.epoch == "" || r.epoch != previous.epoch {
			return 0, 0, false
		}
		return max(0, r.rx-previous.rx), max(0, r.tx-previous.tx), true
	}
	// At most eight devices. A returning or replaced device establishes a
	// baseline; a reset in one direction leaves the other direction intact.
	for _, cur := range r.devices {
		for _, old := range previous.devices {
			if cur.Name != old.Name || cur.Epoch != old.Epoch {
				continue
			}
			comparable = true
			rx = saturatingAddInt64(rx, max(0, cur.RX-old.RX))
			tx = saturatingAddInt64(tx, max(0, cur.TX-old.TX))
			break
		}
	}
	return rx, tx, comparable
}

func (s hostNICSample) reading() nicReading {
	return nicReading{s.CounterEpoch, s.RXBytes, s.TXBytes, s.Counters}
}

func (s nodeLiveNICState) reading() nicReading {
	epoch := s.CounterEpoch
	if epoch == "" && s.InterfaceName != "" {
		// Older live senders omitted the kernel epoch. The caller also
		// requires the same process session before using this fallback.
		epoch = "legacy-interface:" + s.InterfaceName
	}
	return nicReading{epoch, s.RXBytes, s.TXBytes, s.Counters}
}

type nicRateSampler struct {
	previous nicReading
	atMS     int64
}

func (s *nicRateSampler) observe(sample hostNICSample, atMS int64) (float64, float64, bool) {
	if sample.InterfaceName == nicUnavailable {
		*s = nicRateSampler{}
		return 0, 0, false
	}
	current := sample.reading()
	rx, tx, ok := current.delta(s.previous)
	seconds := float64(atMS-s.atMS) / 1000
	s.previous, s.atMS = current, atMS
	if !ok || seconds <= 0 || seconds > 30 {
		return 0, 0, false
	}
	return float64(rx) / seconds, float64(tx) / seconds, true
}
