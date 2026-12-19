package main

import (
	"strings"
	"testing"

	"sharkbite/internal/engine"
)

func TestFinishedMessage(t *testing.T) {
	for _, c := range []struct {
		rec         scanRecord
		disguised   bool
		title, body string
	}{
		{scanRecord{Engine: "Microsoft Defender", Clean: true}, false, "Download finished", "found no threats"},
		{scanRecord{Engine: "Microsoft Defender", Threats: []string{"Trojan:X"}}, false, "⚠ Threat found", "Don't open"},
		{scanRecord{Engine: "ClamAV", Clean: true, TooLarge: []string{"big.iso"}}, false, "Download finished", "too large"},
		{scanRecord{Engine: "Microsoft Defender", Clean: true, SFV: &engine.SFVStatus{Bad: []string{"a.r00"}}}, false, "⚠ Download finished with errors", ".sfv"},
		{scanRecord{Engine: "ClamAV", Error: "scanning is turned off in Settings"}, false, "Download finished", "“Movie” is ready."},
		{scanRecord{Engine: "ClamAV", Error: "ClamAV isn't installed"}, false, "Download finished", "“Movie” is ready."},
		// Not checked, though it should have been: never "ready".
		{scanRecord{Engine: "ClamAV", Error: "scan timed out"}, false, "⚠ Download not scanned", "ClamAV couldn't check “Movie”"},
		{scanRecord{Engine: "ClamAV"}, false, "⚠ Download not scanned", "ClamAV couldn't check “Movie”"},
		{scanRecord{Engine: "Microsoft Defender", Error: "the file is gone (your antivirus may have quarantined it)"}, false, "⚠ Downloaded file is gone", "may have quarantined"},
		{scanRecord{Engine: "Microsoft Defender", Error: "the file is gone (your antivirus may have quarantined it)"}, true, "⚠ Downloaded file is gone", "may have quarantined"},
		// A clean scan doesn't make a disguised program safe; a threat still comes first.
		{scanRecord{Engine: "Microsoft Defender", Clean: true}, true, "⚠ Check before opening", "disguised program"},
		{scanRecord{Engine: "Microsoft Defender", Threats: []string{"Trojan:X"}}, true, "⚠ Threat found", "Don't open"},
	} {
		title, body := finishedMessage("Movie", &c.rec, c.disguised)
		if title != c.title || !strings.Contains(body, c.body) {
			t.Errorf("%+v: %q, %q", c.rec, title, body)
		}
	}
}
