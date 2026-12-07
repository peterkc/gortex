package store_pebble

// Unchecked red-phase adapter. The pre-existing decode has no reservation.
type ContractsSealDecode struct {
	ChargedBytes, JSONBytes, Maps, Arrays uint64
}

type contractsDecodeCapacityError struct{}

func (*contractsDecodeCapacityError) Error() string { return "checked decoded capacity" }

func sealDecodePrice([]byte) (ContractsSealDecode, error) { return ContractsSealDecode{}, nil }

func borrowSealValue[T any](_ *contractsSealBudget, _ string, r row, decode func([]byte) (T, error)) (T, func(), error) {
	v, err := decode(r.value)
	return v, func() {}, err
}
