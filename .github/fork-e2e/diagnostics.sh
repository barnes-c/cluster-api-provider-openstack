#!/usr/bin/env bash

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# 	http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Prints what is needed to understand a failed run. Every command may fail.

set -o nounset -o xtrace

export OS_CLOUD=devstack-admin
export PATH=/opt/stack/data/venv/bin:$PATH

free -m
kubectl get pods -A
kubectl get openstackservers,images.openstack.k-orc.cloud,leases.openstack.k-orc.cloud -o yaml
kubectl logs -n capo-system deployment/capo-controller-manager --tail=300
kubectl logs -n orc-system deployment/orc-controller-manager --tail=100
openstack server list --all-projects --long
openstack network list --long
openstack aggregate list --long
openstack reservation host list
sudo grep -A10 '^\[filter_scheduler\]' /etc/nova/nova.conf
sudo journalctl -u 'devstack@n-sch.service' --no-pager | grep -v log_opt_values | tail -n 150
sudo journalctl -u 'devstack@blazar-m.service' --no-pager | grep -v log_opt_values | tail -n 150
exit 0
