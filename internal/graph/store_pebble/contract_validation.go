package store_pebble

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func compareContractInputs(a, b graph.ContractInputState) int {
	if a.RepoPrefix != b.RepoPrefix {
		return strings.Compare(a.RepoPrefix, b.RepoPrefix)
	}
	return strings.Compare(a.CheckoutID, b.CheckoutID)
}

// Validate both primary rows and reverse references while the seal streams the
// namespace. Unknown or dangling rows cannot disappear in a dense graph copy.
func validateContractSidecar(r baseRows, key []byte) error {
	if key[1] < contractInputNS || key[1] > contractReceiptStampNS {
		return nil
	}
	parts, err := sidecarParts(key)
	if err != nil {
		return err
	}
	switch key[1] {
	case contractInputNS:
		if len(parts) != 2 {
			return invalid("invalid contract input key")
		}
		_, _, err = contractInput(r, parts[0], parts[1])
		return err
	case contractWorkNS:
		if len(parts) != 1 {
			return invalid("invalid contract work key")
		}
		row, _, err := sidecarValue[graph.ContractWork](r, key)
		if err != nil {
			return err
		}
		if row.Token != parts[0] {
			return invalid("contract work token mismatch")
		}
		if err = validateContractWork([]graph.ContractWork{row}); err != nil {
			return err
		}
		token, found, err := sidecarValue[string](r, sidecarKey(contractWorkScopeNS, row.RepoPrefix, row.CheckoutID, row.Token))
		if err != nil {
			return err
		}
		if !found || token != row.Token {
			return invalid("missing contract work scope")
		}
		return nil
	case contractWorkScopeNS:
		if len(parts) != 3 {
			return invalid("invalid contract work scope key")
		}
		token, _, err := sidecarValue[string](r, key)
		if err != nil {
			return err
		}
		row, found, err := sidecarValue[graph.ContractWork](r, sidecarKey(contractWorkNS, token))
		if err != nil {
			return err
		}
		if !found || token != parts[2] || row.RepoPrefix != parts[0] || row.CheckoutID != parts[1] || row.Token != token {
			return invalid("dangling contract work scope")
		}
		return nil
	case contractStateNS:
		if len(parts) != 1 {
			return invalid("invalid contract state key")
		}
		row, _, err := sidecarValue[graph.ContractState](r, key)
		if err != nil {
			return err
		}
		if row.RepoPrefix != parts[0] {
			return invalid("contract state repo mismatch")
		}
		return nil
	case contractBaselineNS:
		if len(parts) != 2 {
			return invalid("invalid contract baseline key")
		}
		_, err := contractBaseline(r, parts[0], parts[1])
		return err
	case contractReceiptNS:
		if len(parts) != 3 {
			return invalid("invalid contract receipt key")
		}
		row, err := contractReceipt(r, parts[0], parts[1], parts[2])
		if err != nil {
			return err
		}
		stamp, found, err := sidecarValue[storage.ContractBoundaryReceiptStamp](r, sidecarKey(contractReceiptStampNS, parts...))
		if err != nil {
			return err
		}
		if !found || stamp.FilePath != row.FilePath || stamp.Fingerprint != row.Fingerprint || stamp.SourceFingerprint != row.SourceFingerprint || stamp.Accepted != row.Accepted {
			return invalid("contract receipt stamp mismatch")
		}
		for _, group := range []struct {
			kind string
			keys []string
		}{{"lookup", row.LookupKeys}, {"produced", row.ProducedKeys}} {
			for _, membership := range group.keys {
				present, found, err := sidecarValue[bool](r, sidecarKey(contractReceiptKeyNS, group.kind, membership, parts[0], parts[1], parts[2]))
				if err != nil {
					return err
				}
				if !found || !present {
					return invalid("missing contract receipt membership")
				}
			}
		}
		count, unknown, keyBytes := 0, 0, 0
		err = scanSidecars[bool](r, sidecarKey(contractReceiptOwnerNS, parts...), func(owner []string, _ bool) (bool, error) {
			if len(owner) != 5 {
				return false, invalid("invalid contract receipt owner key")
			}
			count++
			keyBytes += len(owner[0]) + len(owner[1]) + len(owner[2]) + len(owner[4])
			if owner[3] == "lookup" && owner[4] == graph.ContractBoundaryUnknownMembershipKey {
				unknown++
			}
			return true, nil
		})
		if err != nil {
			return err
		}
		if count-unknown > contractReceiptKeyLimit || count > contractReceiptKeyLimit+1 || keyBytes > 4*contractReceiptPayloadLimit || row.Accepted && count != len(row.LookupKeys)+len(row.ProducedKeys) {
			return errContractReceiptLimit
		}
		return nil
	case contractReceiptStampNS:
		if len(parts) != 3 {
			return invalid("invalid contract stamp key")
		}
		row, err := contractReceipt(r, parts[0], parts[1], parts[2])
		if err != nil {
			return err
		}
		if row == nil {
			return invalid("dangling contract stamp")
		}
		stamp, _, err := sidecarValue[storage.ContractBoundaryReceiptStamp](r, key)
		if err != nil {
			return err
		}
		if stamp.FilePath != row.FilePath || stamp.Fingerprint != row.Fingerprint || stamp.SourceFingerprint != row.SourceFingerprint || stamp.Accepted != row.Accepted {
			return invalid("contract stamp mismatch")
		}
		return nil
	case contractReceiptKeyNS, contractReceiptOwnerNS:
		if len(parts) != 5 {
			return invalid("invalid contract membership key")
		}
		kind, membership, repo, actor, file := parts[0], parts[1], parts[2], parts[3], parts[4]
		if key[1] == contractReceiptOwnerNS {
			repo, actor, file, kind, membership = parts[0], parts[1], parts[2], parts[3], parts[4]
		}
		if kind != "lookup" && kind != "produced" || membership == "" || len(membership) > 8192 {
			return invalid("invalid contract membership")
		}
		present, _, err := sidecarValue[bool](r, key)
		if err != nil {
			return err
		}
		if !present {
			return invalid("false contract membership")
		}
		_, found, err := sidecarValue[storage.ContractBoundaryReceiptStamp](r, sidecarKey(contractReceiptStampNS, repo, actor, file))
		if err != nil {
			return err
		}
		if !found {
			return invalid("dangling contract membership")
		}
		other := sidecarKey(contractReceiptKeyNS, kind, membership, repo, actor, file)
		if key[1] == contractReceiptKeyNS {
			other = sidecarKey(contractReceiptOwnerNS, repo, actor, file, kind, membership)
		}
		value, found, err := sidecarValue[bool](r, other)
		if err != nil {
			return err
		}
		if !found || !value {
			return invalid("missing contract membership reverse reference")
		}
		return nil
	}
	return invalid("unknown contract sidecar")
}
