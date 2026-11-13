package store_pebble

// Adapter replay is owned by SealedGenerations/Attachments, not Operations.
// The current witness still authenticates the durable pointer. Caller-owned
// selected-base outcomes stay retained until a separately approved policy exists.
func retainOperationWitness(manifest *catalogManifest, witness operationWitness) {
	for key, old := range manifest.Operations {
		if old.AdapterPublication {
			delete(manifest.Operations, key)
			manifest.changed("witness/" + key)
		}
	}
	manifest.Operations[witness.Operation] = witness
	manifest.changed("witness/" + witness.Operation)
}
