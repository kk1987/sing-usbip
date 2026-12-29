//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestReadInput(t *testing.T) {
	for name, test := range map[string]struct {
		interfaces [][3]string // class, subclass, protocol
		want       bool
		missing    int // interfaces that are not there yet
	}{
		"mouse with a second HID interface": {[][3]string{{"03", "01", "02"}, {"03", "00", "01"}}, true, 0},
		"keyboard":                          {[][3]string{{"03", "01", "01"}}, true, 0},
		"game controller":                   {[][3]string{{"03", "00", "00"}}, false, 0},
		"security key with a smart card":    {[][3]string{{"03", "01", "01"}, {"03", "00", "00"}, {"0b", "00", "00"}}, false, 0},
		"headset with buttons":              {[][3]string{{"01", "01", "00"}, {"03", "00", "00"}}, false, 0},
		"disk":                              {[][3]string{{"08", "06", "50"}}, false, 0},
		"half there":                        {[][3]string{{"03", "01", "02"}}, false, 1},
		"not configured":                    {nil, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			device := filepath.Join(dir, "5-1")
			if err := os.Mkdir(device, 0o755); err != nil {
				t.Fatal(err)
			}
			count := " " + strconv.Itoa(len(test.interfaces)+test.missing) + "\n" // as sysfs pads it
			if len(test.interfaces) == 0 {
				count = "\n"
			}
			if err := os.WriteFile(filepath.Join(device, "bNumInterfaces"), []byte(count), 0o644); err != nil {
				t.Fatal(err)
			}
			for i, values := range test.interfaces {
				path := filepath.Join(dir, "5-1:1."+strconv.Itoa(i))
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
				for j, attr := range []string{"bInterfaceClass", "bInterfaceSubClass", "bInterfaceProtocol"} {
					if err := os.WriteFile(filepath.Join(path, attr), []byte(values[j]+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			got, ready := readInput(dir, "5-1")
			if wantReady := len(test.interfaces) > 0 && test.missing == 0; got != test.want || ready != wantReady {
				t.Errorf("got %v, ready %v, want %v, %v", got, ready, test.want, wantReady)
			}
		})
	}
}
