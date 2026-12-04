package fatsecretcookie

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseAcceptsAuthCookie(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		input string
	}{
		{name: "bare value", input: "test-ticket"},
		{name: "single cookie", input: ".FSASPXAUTH=test-ticket"},
		{name: "Cookie header", input: "Cookie: ASP.NET_SessionId=session; .FSASPXAUTH=test-ticket; AWSALB=balancer"},
		{name: "cookie list", input: `g_state={"val":1}; AWSALBCORS=other; .FSASPXAUTH=test-ticket`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			authCookie, err := Parse(testCase.input)
			require.NoError(t, err)
			require.Equal(t, Auth("test-ticket"), authCookie)
		})
	}
}

func TestParseRejectsInvalidAuthCookie(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		input string
	}{
		{name: "empty", input: ""},
		{name: "empty auth cookie", input: ".FSASPXAUTH="},
		{name: "header without cookie name", input: "Cookie: test-ticket"},
		{name: "missing auth cookie", input: "AWSALB=test-ticket"},
		{name: "duplicate auth cookie", input: ".FSASPXAUTH=x; .FSASPXAUTH=y"},
		{name: "space in value", input: ".FSASPXAUTH=invalid value"},
		{name: "header injection", input: ".FSASPXAUTH=x\r\nOther: y"},
		{name: "oversized value", input: strings.Repeat("x", 8193)},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			authCookie, err := Parse(testCase.input)
			require.Error(t, err)
			require.Empty(t, authCookie)
		})
	}
}
