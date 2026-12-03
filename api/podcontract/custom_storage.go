// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package podcontract

import (
	"fmt"
	"strings"
)

// ParseCustomStorageAnnotation accepts enabled or disabled after trimming whitespace.
// An absent annotation leaves PageBroker GPU CustomStorage disabled; other present
// values are invalid.
func ParseCustomStorageAnnotation(annotations map[string]string) (bool, error) {
	value, present := annotations[CustomStorageAnnotation]
	if !present {
		return false, nil
	}
	switch strings.TrimSpace(value) {
	case "enabled":
		return true, nil
	case "disabled":
		return false, nil
	default:
		return false, fmt.Errorf("annotation %s: expected enabled or disabled, got %q", CustomStorageAnnotation, value)
	}
}
