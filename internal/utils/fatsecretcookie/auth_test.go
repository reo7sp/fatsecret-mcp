package fatsecretcookie

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	for _, input := range []string{
		"test-ticket",
		".FSASPXAUTH=test-ticket",
		"Cookie: ASP.NET_SessionId=session; .FSASPXAUTH=test-ticket; AWSALB=balancer",
		"g_state={\"val\":1}; AWSALBCORS=other; .FSASPXAUTH=test-ticket",
	} {
		parsed, err := Parse(input)
		require.NoError(t, err)
		require.Equal(t, Auth("test-ticket"), parsed)
	}

	for _, input := range []string{
		"", ".FSASPXAUTH=", "Cookie: test-ticket", "AWSALB=test-ticket",
		".FSASPXAUTH=x; .FSASPXAUTH=y", ".FSASPXAUTH=invalid value",
		".FSASPXAUTH=x\r\nOther: y", strings.Repeat("x", 8193),
	} {
		parsed, err := Parse(input)
		require.Error(t, err)
		require.Empty(t, parsed)
	}
}
