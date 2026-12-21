package repo

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLargeProgramSourceContractCacheRejectsChangedContent(t *testing.T) {
	refs := make([]string, 300)
	catalog := make([]map[string]any, len(refs))
	for i := range refs {
		refs[i] = fmt.Sprintf("opcua:ns=2;s=p%d", i)
		catalog[i] = map[string]any{"id": refs[i], "models": []string{"publish"}}
	}
	raw, err := json.Marshal(catalog)
	require.NoError(t, err)
	source := Source{ID: 11, ConfigRevision: 1, Protocol: "opcua", DesiredState: "enabled", Document: `{"protocol":"opcua"}`, Resources: string(raw)}
	contract, err := programSourceContract(source, refs)
	require.NoError(t, err)
	var workers sync.WaitGroup
	errors := make(chan error, 16)
	for range 16 {
		workers.Go(func() { errors <- contract.validate(source) })
	}
	workers.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	changed := source
	changed.ConfigRevision++
	require.ErrorIs(t, contract.validate(changed), ErrConflict)
	changed = source
	changed.DesiredState = "disabled"
	require.ErrorIs(t, contract.validate(changed), ErrConflict)
	changed = source
	changed.DeletedAt = 1
	require.ErrorIs(t, contract.validate(changed), ErrConflict)
	changed = source
	changed.Document = `{"protocol":"opcua","endpoint":"opc.tcp://changed"}`
	require.ErrorIs(t, contract.validate(changed), ErrConflict)
	changed = source
	catalog[0]["models"] = []string{"subscribe"}
	raw, err = json.Marshal(catalog)
	require.NoError(t, err)
	changed.Resources = string(raw)
	require.ErrorIs(t, contract.validate(changed), ErrConflict)
	changedContract := contract
	changedContract.Resources = append([]ProgramResourceContract(nil), contract.Resources...)
	changedContract.Resources[0].Digest = "changed"
	require.ErrorIs(t, changedContract.validate(source), ErrConflict)
	require.NoError(t, contract.validate(source))
}
