# Appliance detection

## Why detect appliances?

OpenShift Migration Advisor (OMA) assesses a VMware estate for migration to OpenShift Virtualization. It reports on VMs, infrastructure, storage, and networks. Those reports leave a basic question unanswered: what product is this VM running?

That gap matters most for virtual appliances. These are vendor-sealed OVA images such as firewalls, load balancers, backup targets, and network access control (NAC) servers. They bring specific migration risks.

- Some appliances cannot move because the vendor does not support KVM, or because the appliance depends on NSX service insertion or vCenter-orchestrated traffic mirroring.
- Appliances that can move may still need vSphere settings at first boot, such as OVF properties, VMXNET3-only network adapters, or fixed disk geometry. A rebuild can silently break these dependencies.
- Appliances often block migration waves. Teams typically discover them during a Services engagement, after the assessment.

In one customer assessment of 46 appliances, 20 of the 42 virtualisable appliances (48%) could not move as-is. The blockers were concentrated in Cisco Unified Communications and Dell data protection. OMA's existing reports left both the blocking and the migratable appliances unidentified.

Appliance detection uses the collected VM inventory to identify these products during assessment and show which VMs run them.

## How detection works

Appliance detection uses rules to look for evidence that a virtual machine runs a particular appliance. During a collection, the agent checks each active rule against every VM in the collection.

A rule contains one or more conditions. A condition can be a Boolean expression, such as checking the vApp product name or the number of network adapters. It can also check whether the VM’s disk sizes match a known layout.

Each rule sets how many conditions must match. Once that threshold is met, the strongest matching condition determines the detection confidence, up to the limit set by the rule.

The agent saves the result and the evidence behind it, including which conditions matched and what VM values were checked.

## How to create rules

Start with the clues that identify the appliance in the VM inventory. Write each check as a condition, then decide how many conditions must match. A simple expression such as `vapp_product = 'Example Gateway'` checks the product name. A more complex expression such as `nic_count >= 2 and (name ~ /^gw-/ or annotation ~ /Example Gateway/)` requires at least two network adapters and either a VM name starting with `gw-` or an annotation containing `Example Gateway`. The whole expression counts as one condition.

Use a disk geometry condition when the appliance has a known disk layout. List the expected disk sizes in MiB and set how far each size can differ from the VM’s actual disk size. Each listed size must match a separate VM disk. For example, `[40960, 102400]` with a tolerance of `512` requires a disk within 512 MiB of each listed size. In `exact` mode, the VM must have exactly two disks. In `superset` mode, it can have extra disks.

### Rule settings

- **`minMatched`** sets how many conditions must match. For example, if a rule has three conditions and `minMatched` is `2`, any two of the three can satisfy the threshold.
- **`osvVerdict`** records whether the appliance can run on OpenShift Virtualization. Use `supported` if it can run, `conditional` if it needs preparation or has specific requirements, `blocked` if it cannot run, or `unknown` if you don’t know.
- **`category`** describes what the appliance does, such as `Firewall`, `Load Balancing`, or `Backup`.
- **`vendor`** names the company or organization that provides the appliance.

### Condition names

Each condition has a `name` and exactly one of `expression` or `function`. Use each condition name at most once per rule. Set `minMatched` to a whole number from 1 through the number of conditions.

The condition name sets the strength of a match. The expression sets which VM values to check. For example, a condition named `annotation` usually checks the VM's `annotation` field.

| Condition names | Confidence they can provide |
| --- | --- |
| `vapp_product`, `annotation` | High |
| `guest_id`, `os_tools`, `mount_preffix` | Medium |
| `nic_count`, `disk_geometry`, `nested_hv` | Low |
| `name` | Counts toward `minMatched`. A VM name match alone gives no detection. |

`mount_preffix` is an accepted condition name. It can use `in` with a supported text field. The VM model has no mount-prefix field.

## VM fields used by detection

Conditions run against the [`ApplianceVirtualMachine` model](../internal/models/appliances.go). The table shows what the [inventory query](../internal/store/vm_queries.go) fills in today.

| Field | Type | What it checks | Example expressions |
| --- | --- | --- | --- |
| `id` | Text | The VM’s inventory ID. | `id = 'vm-123'` |
| `vapp_product` | Text | The first non-empty vApp product name, ordered by product key. | **Exact** `vapp_product = 'PA-VM'`<br>**Contains** `vapp_product ~ /PA-VM/`<br>**Regex** `vapp_product ~ /^PA-VM$/` |
| `annotation` | Text | The VM’s annotation. | **Exact** `annotation = 'vm-series'`<br>**Contains** `annotation ~ /vm-series/`<br>**Regex** `annotation ~ /(?i)vm-series/` |
| `name` | Text | The VM’s display name. | **Exact** `name = 'pa-vm'`<br>**Contains** `name ~ /pa-vm/`<br>**Regex** `name ~ /(?i)\bpa-vm\b/` |
| `guest_id` | Text | The guest OS value from the VM configuration. | `guest_id in ['otherLinux64Guest']` |
| `os_tools` | Text | The guest OS reported by VMware Tools. | `os_tools ~ /(?i)photon/` |
| `nic_count` | Integer | The number of virtual network adapters. | `nic_count = 2` |
| `nested_hv` | Boolean | The inventory query currently leaves this field at `false`. | `nested_hv = true` |

Use `~ /text/` to check whether a text field contains a substring. In a JSON string, write `\\b` for each `\b` in the VM name pattern.

Use the `disk_geometry` function to check disk capacities in MiB. The inventory query leaves the disk `File` field empty. Missing text values become empty strings, and a missing NIC count becomes `0`.

### Complete rule example

```json
{
  "name": "Example Gateway",
  "vendor": "Example Networks",
  "category": "Firewall",
  "osvVerdict": "unknown",
  "confidence": "high",
  "minMatched": 2,
  "conditions": [
    {
      "name": "vapp_product",
      "expression": "vapp_product = 'Example Gateway'"
    },
    {
      "name": "nic_count",
      "expression": "nic_count >= 2 and nic_count < 8"
    },
    {
      "name": "disk_geometry",
      "function": {
        "name": "disk_geometry",
        "diskGeometry": {
          "disks": [40960, 102400],
          "mode": "superset",
          "toleranceMib": 512
        }
      }
    }
  ]
}
```


### Where to see results

The API paths below are relative to `/api/v2`.

| GET path | What it returns |
| --- | --- |
| `/collections/{id}/appliances` | Detected products and the VMs matched by each rule. |
| `/groups/{groupId}/appliances` | Detected products for the group's VMs in the latest collection. |
| `/collections/{id}/rule-evidences` | Counts of matched, unmatched, missing-data, and skipped rules for each VM. |
| `/groups/{groupId}/rule-evidences` | The same counts for the group's VMs in the latest collection. |
| `/collections/{id}/virtualmachines/{vmId}/rule-evidences` | The saved verdict for each rule on one VM, including the outcome and collected values for each condition that ran. |

See the [v2 API specification](../agent/api/v2/openapi.yaml) for request and response details.

