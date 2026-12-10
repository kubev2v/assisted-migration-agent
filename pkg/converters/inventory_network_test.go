package converters_test

import (
	"encoding/json"

	"github.com/kubev2v/migration-planner/pkg/inventory"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/assisted-migration-agent/pkg/converters"
)

var _ = DescribeTable("inventory network switch conversion",
	func(switchDetails *inventory.NetworkSwitch, expected string) {
		data := inventory.InventoryData{Infra: inventory.InfraData{
			Networks: []inventory.Network{
				{Name: "Storage", Type: "distributed", VlanId: "120", VmsCount: 8, Switch: switchDetails},
			},
		}}

		result := converters.ToAPI(&inventory.Inventory{
			VCenter:  &data,
			Clusters: map[string]inventory.InventoryData{"cluster-1": data},
		})

		full, err := json.Marshal(result.Vcenter.Infra.Networks)
		Expect(err).NotTo(HaveOccurred())
		Expect(full).To(MatchJSON(expected))

		scoped, err := json.Marshal(result.Clusters["cluster-1"].Infra.Networks)
		Expect(err).NotTo(HaveOccurred())
		Expect(scoped).To(MatchJSON(expected))
	},
	Entry("resolved switch with unknown MTU",
		&inventory.NetworkSwitch{Name: "vDS-Storage", Type: "distributed"},
		`[{"name":"Storage","type":"distributed","vlanId":"120","vmsCount":8,"switch":{"name":"vDS-Storage","type":"distributed","mtu":null}}]`,
	),
	Entry("unresolved switch", nil,
		`[{"name":"Storage","type":"distributed","vlanId":"120","vmsCount":8}]`,
	),
)
