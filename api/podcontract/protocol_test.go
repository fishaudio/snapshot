// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package podcontract

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestGetRestoreFromSnapshotName(t *testing.T) {
	t.Run("ignores unrelated metadata", func(t *testing.T) {
		name, err := GetRestoreFromSnapshotName(map[string]string{
			RestoreFromAnnotation: "snapshot-a",
			"example.com/team":    "inference",
		})
		if err != nil || name != "snapshot-a" {
			t.Fatalf("GetRestoreFromSnapshotName() = %q, %v", name, err)
		}
	})

	for name, annotations := range map[string]map[string]string{
		"missing": {},
		"empty":   {RestoreFromAnnotation: " "},
		"invalid": {RestoreFromAnnotation: "Bad_Name"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := GetRestoreFromSnapshotName(annotations)
			if err == nil {
				t.Fatal("GetRestoreFromSnapshotName() unexpectedly succeeded")
			}
		})
	}
}

func TestContainerMappingsFromAnnotations(t *testing.T) {
	t.Run("defaults to captured container", func(t *testing.T) {
		got, err := ContainerMappingsFromAnnotations(nil, "main")
		if err != nil {
			t.Fatal(err)
		}
		want := []ContainerMapping{{Source: "main", Destination: "main"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("mappings = %#v, want %#v", got, want)
		}
	})

	t.Run("parses one source to many destinations", func(t *testing.T) {
		got, err := ContainerMappingsFromAnnotations(map[string]string{
			RestoreContainerMapAnnotation: " main = engine-0,main=engine-1 ",
		}, "main")
		if err != nil {
			t.Fatal(err)
		}
		want := []ContainerMapping{
			{Source: "main", Destination: "engine-0"},
			{Source: "main", Destination: "engine-1"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("mappings = %#v, want %#v", got, want)
		}
	})

	for name, value := range map[string]string{
		"empty":           "",
		"missing equals":  "main",
		"too many equals": "main=engine=0",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ContainerMappingsFromAnnotations(map[string]string{
				RestoreContainerMapAnnotation: value,
			}, "main")
			if err == nil {
				t.Fatal("ContainerMappingsFromAnnotations() unexpectedly succeeded")
			}
		})
	}
}

func TestContainerMappingString(t *testing.T) {
	for _, mapping := range []ContainerMapping{
		{Source: "main", Destination: "server"},
		{Source: "main", Destination: "main"},
	} {
		want := mapping.Source + "=" + mapping.Destination
		if got := mapping.String(); got != want {
			t.Fatalf("%#v.String() = %q, want %q", mapping, got, want)
		}
		parsed, err := ContainerMappingsFromAnnotations(map[string]string{
			RestoreContainerMapAnnotation: mapping.String(),
		}, "")
		if err != nil || !reflect.DeepEqual(parsed, []ContainerMapping{mapping}) {
			t.Fatalf("ContainerMappingsFromAnnotations(%q) = %#v, %v; want %#v", mapping.String(), parsed, err, mapping)
		}
	}
}

func TestValidateContainerMappings(t *testing.T) {
	valid := []ContainerMapping{
		{Source: "main", Destination: "engine-0"},
		{Source: "main", Destination: "engine-1"},
	}
	if err := ValidateContainerMappings(valid, "main"); err != nil {
		t.Fatal(err)
	}

	tests := map[string]struct {
		mappings []ContainerMapping
		source   string
	}{
		"empty":               {source: "main"},
		"empty source":        {mappings: []ContainerMapping{{Source: "", Destination: "engine-0"}}, source: "main"},
		"empty destination":   {mappings: []ContainerMapping{{Source: "main", Destination: ""}}, source: "main"},
		"invalid source":      {mappings: []ContainerMapping{{Source: "Main", Destination: "engine-0"}}, source: "main"},
		"invalid destination": {mappings: []ContainerMapping{{Source: "main", Destination: "Engine_0"}}, source: "main"},
		"source mismatch":     {mappings: []ContainerMapping{{Source: "worker", Destination: "engine-0"}}, source: "main"},
		"multiple sources": {
			mappings: []ContainerMapping{
				{Source: "main", Destination: "engine-0"},
				{Source: "worker", Destination: "engine-1"},
			},
			source: "main",
		},
		"duplicate destination": {
			mappings: []ContainerMapping{
				{Source: "main", Destination: "engine-0"},
				{Source: "main", Destination: "engine-0"},
			},
			source: "main",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if err := ValidateContainerMappings(test.mappings, test.source); err == nil {
				t.Fatal("ValidateContainerMappings() unexpectedly succeeded")
			}
		})
	}
}

func TestFormatRestoreContainerIDs(t *testing.T) {
	for name, tc := range map[string]struct {
		ids  map[string]string
		want string
	}{
		"no destination":  {ids: map[string]string{}, want: ""},
		"one destination": {ids: map[string]string{"main": "abc"}, want: "main=abc"},
		"sorted by destination": {
			ids:  map[string]string{"engine-1": "def", "engine-0": "abc"},
			want: "engine-0=abc,engine-1=def",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := FormatRestoreContainerIDs(tc.ids)
			if got != tc.want {
				t.Fatalf("FormatRestoreContainerIDs() = %q, want %q", got, tc.want)
			}
			parsed, ok := RestoreContainerIDsFromAnnotations(map[string]string{RestoreContainerIDsAnnotation: got})
			if !ok || !reflect.DeepEqual(parsed, tc.ids) {
				t.Fatalf("RestoreContainerIDsFromAnnotations() = %v, %v; want %v", parsed, ok, tc.ids)
			}
		})
	}
}

func TestRestoreContainerIDsFromAnnotations(t *testing.T) {
	if ids, ok := RestoreContainerIDsFromAnnotations(nil); ok || ids != nil {
		t.Fatalf("RestoreContainerIDsFromAnnotations(nil) = %v, %v; want no record", ids, ok)
	}
	for name, tc := range map[string]struct {
		raw  string
		want map[string]string
	}{
		"empty": {raw: "", want: map[string]string{}},
		"spaces around pairs": {
			raw:  " engine-0=abc , engine-1=def ",
			want: map[string]string{"engine-0": "abc", "engine-1": "def"},
		},
		"no separator":   {raw: "main,engine-0=abc", want: map[string]string{"engine-0": "abc"}},
		"no destination": {raw: "=abc,engine-0=def", want: map[string]string{"engine-0": "def"}},
		"no container":   {raw: "main=,engine-0=def", want: map[string]string{"engine-0": "def"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := RestoreContainerIDsFromAnnotations(map[string]string{RestoreContainerIDsAnnotation: tc.raw})
			if !ok || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("RestoreContainerIDsFromAnnotations(%q) = %v, %v; want %v", tc.raw, got, ok, tc.want)
			}
		})
	}
}

func TestSkipCompatCheckFromAnnotations(t *testing.T) {
	cases := map[string]bool{
		"true":  true,
		"True":  true,
		"1":     true,
		"false": false,
		"0":     false,
		" true": true,
		// A value nobody parses as a boolean leaves the gate on. Turning it off
		// by accident is the expensive direction: a restore that should have
		// been refused instead fails somewhere inside CRIU.
		"yes":         false,
		"":            false,
		"TRUE-ISH":    false,
		"true please": false,
	}
	for value, want := range cases {
		annotations := map[string]string{SkipCompatCheckAnnotation: value}
		if got := SkipCompatCheckFromAnnotations(annotations); got != want {
			t.Errorf("SkipCompatCheckFromAnnotations(%q) = %v, want %v", value, got, want)
		}
	}

	if SkipCompatCheckFromAnnotations(nil) {
		t.Error("an unannotated pod asked to skip the compatibility gate")
	}
}

func TestRestoreCompleteRoundTrip(t *testing.T) {
	data := FormatRestoreComplete(RestoreComplete{PID: 4242})
	if string(data) != "pid=4242\n" {
		t.Fatalf("FormatRestoreComplete() = %q", data)
	}
	got, err := ParseRestoreComplete(data)
	if err != nil || got != (RestoreComplete{PID: 4242}) {
		t.Fatalf("ParseRestoreComplete() = %+v, %v", got, err)
	}
}

func TestRestoreCompleteRoundTripsAnAttempt(t *testing.T) {
	want := RestoreComplete{PID: 4242, Attempt: "5f0c2a9e-7d1b-4c3a-9e8f-2b6d4a1c0e37"}
	data := FormatRestoreComplete(want)
	if string(data) != "pid=4242\nattempt=5f0c2a9e-7d1b-4c3a-9e8f-2b6d4a1c0e37\n" {
		t.Fatalf("FormatRestoreComplete() = %q", data)
	}
	got, err := ParseRestoreComplete(data)
	if err != nil || got != want {
		t.Fatalf("ParseRestoreComplete() = %+v, %v", got, err)
	}
}

func TestRestoreCompleteRoundTripsAGroupContainer(t *testing.T) {
	want := RestoreComplete{PID: 42, Attempt: "restore-uid", ContainerID: "container-id"}
	data := FormatRestoreComplete(want)
	if string(data) != "pid=42\nattempt=restore-uid\ncontainerID=container-id\n" {
		t.Fatalf("FormatRestoreComplete() = %q", data)
	}
	got, err := ParseRestoreComplete(data)
	if err != nil || got != want {
		t.Fatalf("ParseRestoreComplete() = %+v, %v, want %+v", got, err, want)
	}
}

func TestParseRestoreComplete(t *testing.T) {
	t.Run("ignores unknown keys and blank lines", func(t *testing.T) {
		got, err := ParseRestoreComplete([]byte("future=x\n\n pid=7 \n"))
		if err != nil || got != (RestoreComplete{PID: 7}) {
			t.Fatalf("ParseRestoreComplete() = %+v, %v", got, err)
		}
	})

	t.Run("ignores unknown keys next to an attempt", func(t *testing.T) {
		got, err := ParseRestoreComplete([]byte("attempt=uid-1\nfuture=x\npid=7\n"))
		if err != nil || got != (RestoreComplete{PID: 7, Attempt: "uid-1"}) {
			t.Fatalf("ParseRestoreComplete() = %+v, %v", got, err)
		}
	})

	for name, data := range map[string]string{
		"empty":             "",
		"legacy done":       "done\n",
		"missing pid":       "future=x\n",
		"attempt only":      "attempt=uid-1\n",
		"non-numeric":       "pid=abc\n",
		"zero":              "pid=0\n",
		"negative":          "pid=-1\n",
		"duplicate pid":     "pid=1\npid=2\n",
		"empty attempt":     "pid=1\nattempt=\n",
		"duplicate attempt": "pid=1\nattempt=uid-1\nattempt=uid-2\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := ParseRestoreComplete([]byte(data)); err == nil {
				t.Fatalf("ParseRestoreComplete(%q) = %+v, want error", data, got)
			}
		})
	}
}

func TestRestoreFailedByAgent(t *testing.T) {
	if !RestoreFailedByAgent(FormatAgentRestoreFailed()) {
		t.Fatalf("RestoreFailedByAgent(%q) = false, want true", FormatAgentRestoreFailed())
	}
	for name, data := range map[string]string{
		"agent among other lines": "a workload's note\nowner=agent\n",
		"padded":                  "  owner=agent  \n",
		"spaced":                  "owner = agent\n",
	} {
		t.Run(name, func(t *testing.T) {
			if !RestoreFailedByAgent([]byte(data)) {
				t.Fatalf("RestoreFailedByAgent(%q) = false, want true", data)
			}
		})
	}
	// Workloads write restore-failed in any form; none of these is the agent's.
	for name, data := range map[string]string{
		"empty":                    "",
		"earlier agent":            "failed\n",
		"free text":                "cold start without a restore (no restore within --restore-timeout)\n",
		"workload owner":           "owner=workload\n",
		"agent named in free text": "owner: agent\n",
		"first owner line decides": "owner=workload\nowner=agent\n",
	} {
		t.Run(name, func(t *testing.T) {
			if RestoreFailedByAgent([]byte(data)) {
				t.Fatalf("RestoreFailedByAgent(%q) = true, want false", data)
			}
		})
	}
}

func TestRestoreClaimRoundTrip(t *testing.T) {
	for name, tc := range map[string]struct {
		claim RestoreClaim
		want  string
	}{
		"agent": {
			claim: RestoreClaim{Owner: ControlFileOwnerAgent, ContainerID: "abc123"},
			want:  "owner=agent\ncontainer=abc123\n",
		},
		"workload": {claim: RestoreClaim{Owner: ControlFileOwnerWorkload}, want: "owner=workload\n"},
	} {
		t.Run(name, func(t *testing.T) {
			data := FormatRestoreClaim(tc.claim)
			if string(data) != tc.want {
				t.Fatalf("FormatRestoreClaim() = %q, want %q", data, tc.want)
			}
			got, err := ParseRestoreClaim(data)
			if err != nil || got != tc.claim {
				t.Fatalf("ParseRestoreClaim() = %+v, %v", got, err)
			}
		})
	}
}

func TestParseRestoreClaim(t *testing.T) {
	t.Run("ignores unknown keys and blank lines", func(t *testing.T) {
		got, err := ParseRestoreClaim([]byte("since=2026-11-15\n\n owner=workload \n"))
		if err != nil || got != (RestoreClaim{Owner: ControlFileOwnerWorkload}) {
			t.Fatalf("ParseRestoreClaim() = %+v, %v", got, err)
		}
	})
	t.Run("trims spaces around keys and values", func(t *testing.T) {
		got, err := ParseRestoreClaim([]byte("owner = agent\n container =abc123 \n"))
		if err != nil || got != (RestoreClaim{Owner: ControlFileOwnerAgent, ContainerID: "abc123"}) {
			t.Fatalf("ParseRestoreClaim() = %+v, %v", got, err)
		}
	})

	// A creator that stopped before writing, or is still writing, leaves a
	// claim without an owner; one that speaks another protocol names another.
	for name, data := range map[string]string{
		"empty":           "",
		"no owner":        "container=abc123\n",
		"free text":       "claimed\n",
		"duplicate owner": "owner=agent\nowner=workload\n",
		"empty owner":     "owner=\n",
		"unknown owner":   "owner=operator\n",
		"partial owner":   "owner=work",
		"owner in case":   "owner=Agent\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := ParseRestoreClaim([]byte(data)); err == nil {
				t.Fatalf("ParseRestoreClaim(%q) = %+v, want error", data, got)
			}
		})
	}
}

func TestRestoreClaimHeldByAgentFor(t *testing.T) {
	agent := RestoreClaim{Owner: ControlFileOwnerAgent, ContainerID: "abc123"}
	if !agent.HeldByAgentFor("abc123") {
		t.Fatal("the agent's claim on the same container must be its own")
	}
	for name, tc := range map[string]struct {
		claim     RestoreClaim
		container string
	}{
		"an earlier container":    {claim: agent, container: "def456"},
		"no container to compare": {claim: RestoreClaim{Owner: ControlFileOwnerAgent}, container: ""},
		"the workload's claim":    {claim: RestoreClaim{Owner: ControlFileOwnerWorkload}, container: "abc123"},
		"a workload naming itself": {
			claim:     RestoreClaim{Owner: ControlFileOwnerWorkload, ContainerID: "abc123"},
			container: "abc123",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.claim.HeldByAgentFor(tc.container) {
				t.Fatalf("%+v.HeldByAgentFor(%q) = true, want false", tc.claim, tc.container)
			}
		})
	}
}

func TestIsReservedControlFile(t *testing.T) {
	reserved := []string{
		RestoreCompleteFile, RestoreFailedFile, RestoreClaimFile, ColdStartFile, RefreshEnvironmentFile,
		RestoreProxyBinaryName, CUDAJobFileName,
	}
	for _, name := range reserved {
		if !IsReservedControlFile(name) {
			t.Errorf("IsReservedControlFile(%q) = false, want true", name)
		}
	}
	// The workload writes ready-for-snapshot itself, so a probe may read it.
	for _, name := range []string{ReadyForSnapshotFile, "released", ""} {
		if IsReservedControlFile(name) {
			t.Errorf("IsReservedControlFile(%q) = true, want false", name)
		}
	}
}

func TestRestoreRequested(t *testing.T) {
	for name, tc := range map[string]struct {
		annotations map[string]string
		want        bool
	}{
		"restore-from":     {annotations: map[string]string{RestoreFromAnnotation: "snapshot-a"}, want: true},
		"restore-from-map": {annotations: map[string]string{RestoreFromMapAnnotation: "main=snapshot-a"}, want: true},
		"container map":    {annotations: map[string]string{RestoreContainerMapAnnotation: "main=engine-0"}},
		"none":             {annotations: map[string]string{"example.com/team": "inference"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := RestoreRequested(tc.annotations); got != tc.want {
				t.Fatalf("RestoreRequested() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGetRestoreFromSnapshotNameRejectsRestoreFromMap(t *testing.T) {
	_, err := GetRestoreFromSnapshotName(map[string]string{
		RestoreFromAnnotation:    "snapshot-a",
		RestoreFromMapAnnotation: "main=snapshot-a",
	})
	if err == nil {
		t.Fatal("GetRestoreFromSnapshotName() accepted a Pod that also sets restore-from-map")
	}
}

func TestSnapshotMappingsFromAnnotations(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		got, err := SnapshotMappingsFromAnnotations(map[string]string{RestoreFromAnnotation: "snapshot-a"})
		if err != nil || got != nil {
			t.Fatalf("SnapshotMappingsFromAnnotations() = %#v, %v", got, err)
		}
	})

	t.Run("parses one PodSnapshot per destination", func(t *testing.T) {
		got, err := SnapshotMappingsFromAnnotations(map[string]string{
			RestoreFromMapAnnotation: " prefill = snap-prefill,decode=snap-decode ",
			"example.com/team":       "inference",
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []SnapshotMapping{
			{Destination: "prefill", SnapshotName: "snap-prefill"},
			{Destination: "decode", SnapshotName: "snap-decode"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("mappings = %#v, want %#v", got, want)
		}
	})

	t.Run("two destinations may name one PodSnapshot", func(t *testing.T) {
		got, err := SnapshotMappingsFromAnnotations(map[string]string{
			RestoreFromMapAnnotation: "engine-0=snapshot-a,engine-1=snapshot-a,decode=snap-decode",
		})
		if err != nil || len(got) != 3 {
			t.Fatalf("SnapshotMappingsFromAnnotations() = %#v, %v", got, err)
		}
	})

	tooMany := make([]string, 0, MaxSnapshotMappings+1)
	for i := range MaxSnapshotMappings + 1 {
		tooMany = append(tooMany, fmt.Sprintf("engine-%d=snapshot-a", i))
	}
	for name, annotations := range map[string]map[string]string{
		"empty":                   {RestoreFromMapAnnotation: ""},
		"missing equals":          {RestoreFromMapAnnotation: "prefill"},
		"too many equals":         {RestoreFromMapAnnotation: "prefill=snap=a"},
		"empty entry":             {RestoreFromMapAnnotation: "prefill=snap-prefill,"},
		"empty destination":       {RestoreFromMapAnnotation: "=snap-prefill"},
		"empty snapshot":          {RestoreFromMapAnnotation: "prefill="},
		"invalid destination":     {RestoreFromMapAnnotation: "Prefill_0=snap-prefill"},
		"invalid snapshot":        {RestoreFromMapAnnotation: "prefill=Bad_Name"},
		"duplicate destination":   {RestoreFromMapAnnotation: "prefill=snap-a,prefill=snap-b"},
		"too many destinations":   {RestoreFromMapAnnotation: strings.Join(tooMany, ",")},
		"with restore-from":       {RestoreFromMapAnnotation: "prefill=snap-prefill", RestoreFromAnnotation: "snap-prefill"},
		"with empty restore-from": {RestoreFromMapAnnotation: "prefill=snap-prefill", RestoreFromAnnotation: ""},
		"with container map": {
			RestoreFromMapAnnotation:      "prefill=snap-prefill",
			RestoreContainerMapAnnotation: "main=prefill",
		},
		"with a pod group": {
			RestoreFromMapAnnotation:   "prefill=snap-prefill",
			RestoreFromGroupAnnotation: "group-a",
		},
		"with a pod group's claim": {
			RestoreFromMapAnnotation:  "prefill=snap-prefill",
			RestoreGroupUIDAnnotation: "group-uid",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := SnapshotMappingsFromAnnotations(annotations); err == nil {
				t.Fatalf("SnapshotMappingsFromAnnotations() = %#v, want error", got)
			}
		})
	}
}

func TestValidateSnapshotMappingsLimit(t *testing.T) {
	mappings := make([]SnapshotMapping, 0, MaxSnapshotMappings+1)
	for i := range MaxSnapshotMappings {
		mappings = append(mappings, SnapshotMapping{Destination: fmt.Sprintf("engine-%d", i), SnapshotName: "snapshot-a"})
	}
	if err := ValidateSnapshotMappings(mappings); err != nil {
		t.Fatalf("ValidateSnapshotMappings() rejected %d mappings: %v", len(mappings), err)
	}
	mappings = append(mappings, SnapshotMapping{Destination: "engine-extra", SnapshotName: "snapshot-a"})
	if err := ValidateSnapshotMappings(mappings); err == nil {
		t.Fatalf("ValidateSnapshotMappings() accepted %d mappings", len(mappings))
	}
}
