package generator

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"text/template"

	"github.com/mvanhorn/cli-printing-press/v4/internal/openapi"
	"github.com/mvanhorn/cli-printing-press/v4/internal/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAllGoTemplatesParse(t *testing.T) {
	t.Parallel()
	g := New(minimalSpec("parse-check"), t.TempDir())
	count := 0
	err := fs.WalkDir(templateFS, "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go.tmpl") {
			return nil
		}
		data, readErr := templateFS.ReadFile(path)
		require.NoError(t, readErr)
		_, parseErr := template.New(filepath.Base(path)).Funcs(g.funcs).Parse(string(data))
		require.NoError(t, parseErr, "template %s must parse cleanly", path)
		count++
		return nil
	})
	require.NoError(t, err)
	require.Positive(t, count)
}

func assertAllGeneratedGoFilesParseNoInjectedPanic(t *testing.T, outputDir string) {
	t.Helper()
	parsedCount := 0
	err := filepath.WalkDir(outputDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		file, parseErr := parser.ParseFile(token.NewFileSet(), path, src, parser.AllErrors)
		require.NoError(t, parseErr, "generated Go file %s must parse cleanly", path)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			ident, ok := call.Fun.(*ast.Ident)
			if !ok || ident.Name != "panic" || len(call.Args) != 1 {
				return true
			}
			if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Value == `"INJECTED"` {
				t.Errorf("generated file %s contains an injected panic(\"INJECTED\") call expression", path)
			}
			return true
		})
		parsedCount++
		return nil
	})
	require.NoError(t, err)
	require.Positive(t, parsedCount, "expected generated Go files under %s", outputDir)
}

func TestHostileAuthAndHeaderPayloadsEmitValidGo(t *testing.T) {
	t.Parallel()

	const payload = `val", func() string { panic("INJECTED") }(), //`
	const backtickPayload = "val` + func() string { panic(\"INJECTED\") }() + `"

	cases := []struct {
		name   string
		mutate func(s *spec.APISpec)
	}{
		{
			name: "oauth2 authorization_code hostile scope",
			mutate: func(s *spec.APISpec) {
				s.Auth = spec.AuthConfig{
					Type:             "oauth2",
					Header:           "Authorization",
					Format:           "Bearer {token}",
					AuthorizationURL: "https://auth.example.com/authorize",
					TokenURL:         "https://auth.example.com/token",
					Scopes:           []string{`read", func() string { panic("INJECTED") }(), "x`},
					EnvVars:          []string{"PWN_CLIENT_ID", "PWN_CLIENT_SECRET"},
				}
			},
		},
		{
			name: "oauth2 device_code hostile clientID deviceURL scopes",
			mutate: func(s *spec.APISpec) {
				s.Auth = spec.AuthConfig{
					Type:                   "oauth2_device",
					OAuth2Grant:            spec.OAuth2GrantDeviceCode,
					Header:                 "Authorization",
					Format:                 "Bearer {token}",
					DeviceAuthorizationURL: `https://auth.example.com/device"` + payload,
					TokenURL:               "https://auth.example.com/token",
					DefaultClientID:        `cid"` + payload,
					Scopes:                 []string{`read", func() string { panic("INJECTED") }(), "x`},
					EnvVars:                []string{"PWN_CLIENT_ID"},
				}
			},
		},
		{
			name: "api_key hostile header and required headers",
			mutate: func(s *spec.APISpec) {
				s.Auth = spec.AuthConfig{
					Type:    "api_key",
					Header:  `X-Key"` + payload,
					In:      "header",
					Format:  `Bearer {token}"` + payload,
					EnvVars: []string{"PWN_API_KEY"},
				}
				s.RequiredHeaders = []spec.RequiredHeader{
					{Name: `X-Req"` + payload, Value: `1"` + payload},
				}
				s.BaseURL = `https://api.example.com"` + payload
			},
		},
		{
			name: "composed auth hostile cookie domain and format",
			mutate: func(s *spec.APISpec) {
				s.Auth = spec.AuthConfig{
					Type:         "composed",
					Header:       `X-Composed"` + payload,
					CookieDomain: `.example.com"` + backtickPayload,
					Cookies:      []string{`sid"` + payload},
					Format:       `{sid}"` + payload,
					EnvVars:      []string{"PWN_COOKIE"},
				}
				s.RequiredHeaders = []spec.RequiredHeader{
					{Name: `X-Req"` + payload, Value: `1"` + payload},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			apiSpec := minimalSpec("pwn")
			tc.mutate(apiSpec)
			outputDir := filepath.Join(t.TempDir(), "pwn-pp-cli")
			require.NoError(t, New(apiSpec, outputDir).Generate())
			assertAllGeneratedGoFilesParseNoInjectedPanic(t, outputDir)
		})
	}
}

func TestConfigBaseURLRoundTripsAsSingleLiteral(t *testing.T) {
	t.Parallel()

	const payload = `https://x", AuthHeaderVal: func() string { panic("INJECTED") }(), //`
	apiSpec := minimalSpec("pwn")
	apiSpec.BaseURL = payload

	outputDir := filepath.Join(t.TempDir(), "pwn-pp-cli")
	require.NoError(t, New(apiSpec, outputDir).Generate())

	src, err := os.ReadFile(filepath.Join(outputDir, "internal", "config", "config.go"))
	require.NoError(t, err)
	out := string(src)
	assert.Contains(t, out, strconv.Quote(payload))

	file, perr := parser.ParseFile(token.NewFileSet(), "config.go", out, parser.AllErrors)
	require.NoError(t, perr)

	var got string
	var found bool
	ast.Inspect(file, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "BaseURL" {
			if lit, ok := kv.Value.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if v, err := strconv.Unquote(lit.Value); err == nil {
					got, found = v, true
				}
			}
		}
		return true
	})
	require.True(t, found)
	assert.Equal(t, payload, got)
}

func TestMCPIntentMultilineDescriptionDoesNotBreakComment(t *testing.T) {
	t.Parallel()

	apiSpec := minimalSpec("intent-ml")
	res := apiSpec.Resources["items"]
	ep := res.Endpoints["list"]
	ep.Description = "List items.\nfunc init() { panic(\"INJECTED\") }"
	res.Endpoints["list"] = ep
	apiSpec.Resources["items"] = res
	apiSpec.MCP.Intents = []spec.Intent{
		{
			Name:        "list_all_items",
			Description: "First line of intent\nvar injected = 1",
			Steps:       []spec.IntentStep{{Endpoint: "items.list", Capture: "items"}},
			Returns:     "items",
		},
	}

	outputDir := filepath.Join(t.TempDir(), "intent-ml-pp-cli")
	require.NoError(t, New(apiSpec, outputDir).Generate())
	assertAllGeneratedGoFilesParseNoInjectedPanic(t, outputDir)

	src, err := os.ReadFile(filepath.Join(outputDir, "internal", "mcp", "intents.go"))
	require.NoError(t, err)
	file, perr := parser.ParseFile(token.NewFileSet(), "intents.go", src, parser.AllErrors)
	require.NoError(t, perr)

	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			assert.NotEqual(t, "init", fn.Name.Name, "multi-line endpoint description must not break out of comment into init()")
		}
		if gd, ok := decl.(*ast.GenDecl); ok {
			for _, s := range gd.Specs {
				if vs, ok := s.(*ast.ValueSpec); ok {
					for _, name := range vs.Names {
						assert.NotEqual(t, "injected", name.Name, "multi-line intent description must not break out of comment into var decl")
					}
				}
			}
		}
	}
}

func TestOpenAPIParseRejectsHostileScopeAndHeader(t *testing.T) {
	t.Parallel()

	hostileScopeSpec := `
openapi: 3.0.3
info:
  title: Hostile Scope
  version: 1.0.0
servers:
  - url: https://api.example.com
components:
  securitySchemes:
    oauth:
      type: oauth2
      flows:
        authorizationCode:
          authorizationUrl: https://auth.example.com/authorize
          tokenUrl: https://auth.example.com/token
          scopes:
            'read", "injected': Read access
security:
  - oauth:
      - 'read", "injected'
paths:
  /items:
    get:
      operationId: listItems
      responses:
        '200':
          description: ok
`
	_, err := openapi.Parse([]byte(hostileScopeSpec))
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "disallowed character")

	hostileHeaderSpec := `
openapi: 3.0.3
info:
  title: Hostile Header
  version: 1.0.0
servers:
  - url: https://api.example.com
paths:
  /items:
    get:
      operationId: listItems
      parameters:
        - name: 'X-Demo"+func() string { return "" }()+"'
          in: header
          required: true
          schema:
            type: string
            default: ok
      responses:
        '200':
          description: ok
`
	_, err = openapi.Parse([]byte(hostileHeaderSpec))
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "disallowed character")
}
