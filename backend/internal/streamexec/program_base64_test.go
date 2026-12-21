package streamexec

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProgramAtobBinary(t *testing.T) {
	req := programRequest(`module.exports=api=>{api.stream.onRequest({id:"r"},()=>{const data=atob("AP+A");return [data.charCodeAt(0),data.charCodeAt(1),data.charCodeAt(2)];});};`, "r")
	result, err := ExecuteProgram(context.Background(), req, nil)
	require.NoError(t, err)
	require.JSONEq(t, `[0,255,128]`, string(result.Data))

	req = programRequest(`module.exports=api=>{api.stream.onRequest({id:"r"},()=>atob("invalid!"));};`, "r")
	_, err = ExecuteProgram(context.Background(), req, nil)
	require.ErrorIs(t, err, ErrExecution)
}
