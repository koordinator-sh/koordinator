/*
Copyright 2022 The Koordinator Authors.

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

package main

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	resourceconifg "github.com/koordinator-sh/koordinator/cmd/koord-device-daemon/config/v1"
	"github.com/koordinator-sh/koordinator/pkg/device-daemon/resource"
)

type failingManager struct{}

func (failingManager) GetDeviceVendor() string { return "fake" }

func (failingManager) GetDevices() ([]resource.Device, error) {
	return nil, errors.New("driver not ready")
}

func (failingManager) GetDriverVersion() (string, error) { return "", nil }

func TestRunReturnsPrinterInitError(t *testing.T) {
	oneshot := true
	config := &resourceconifg.Config{}
	config.Flags.KDD = &resourceconifg.KDDCommandLineFlags{Oneshot: &oneshot}
	d := &resourceFeatureDiscovery{
		manager: map[string]resource.Manager{"fake": failingManager{}},
		config:  config,
	}

	restart, err := d.run(nil)

	assert.False(t, restart)
	assert.ErrorContains(t, err, "error getting fake devices: driver not ready")
}
