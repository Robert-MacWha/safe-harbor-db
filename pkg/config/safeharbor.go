package config

import "github.com/ethereum/go-ethereum/common"

const (
	LegacyRegistry = "0x8f72fcf695523a6fc7dd97eafdd7a083c386b7b6"
	V2Registry     = "0x1eacd100b0546e433fbf4d773109cad482c34686"
	V3Registry     = "0x326733493e143b8904716e7a64a9f4fb6a185a2c"
)

type Registry struct {
	Chain      int
	Version    int
	Address    string
	FirstBlock uint64
}

func (r Registry) Contract() common.Address {
	return common.HexToAddress(r.Address)
}

var DiscoveryRegistries = []Registry{
	{1, 3, V3Registry, 24334395},
	{56, 3, V3Registry, 80328477},
	{137, 3, V3Registry, 82552150},
	{8453, 3, V3Registry, 43148342},
	{1, 1, LegacyRegistry, 20916686},
	{10, 1, LegacyRegistry, 127314180},
	{56, 1, LegacyRegistry, 43549605},
	{100, 1, LegacyRegistry, 36755756},
	{137, 1, LegacyRegistry, 62878808},
	{324, 1, "0x5f5eec1a37f42883df9dacdab11985467f813877", 49808666},
	{8453, 1, LegacyRegistry, 21718976},
	{42161, 1, LegacyRegistry, 268968159},
	{43114, 1, LegacyRegistry, 52406334},
	{1, 2, V2Registry, 23021679},
	{56, 2, V2Registry, 55670039},
	{137, 2, V2Registry, 74565966},
	{1, 2, "0xc8c53c0dd6830e15af3263d718203e1b534c8abe", 22899666},
	{56, 2, "0xc8c53c0dd6830e15af3263d718203e1b534c8abe", 53680787},
	{1, 2, "0xca15fff400e853d497facc5456ec0231fdbcf20e", 22296274},
}

var ImportRegistries = append(append([]Registry(nil), DiscoveryRegistries...),
	Registry{1101, 1, LegacyRegistry, 17196180},
	Registry{42170, 1, LegacyRegistry, 77498715},
	Registry{11155111, 2, V2Registry, 8864258},
	Registry{11155111, 2, "0x89e619e36c0d80c2f5a4f39509da354a50fd4214", 8863687},
	Registry{11155111, 2, "0xca15fff400e853d497facc5456ec0231fdbcf20e", 8131693},
)

func (r Registry) Production() bool {
	if r.Chain == 1101 {
		return true
	}
	for _, production := range DiscoveryRegistries {
		if production == r {
			return true
		}
	}
	return false
}

func (r Registry) ContractVersion() string {
	return [...]string{"", "1.0.0", "1.1.0", "3.0.0"}[r.Version]
}
