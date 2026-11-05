package convert

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

var updateGolden = flag.Bool("update", false, "update golden want.json snapshots")

func TestGolden(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		run  func(input []byte) (any, error)
	}{
		{
			name: "openai_to_canon/basic_and_system",
			run: func(input []byte) (any, error) {
				req, err := ParseOpenAIChatRequest(input)
				if err != nil {
					return nil, err
				}
				return OpenAIChatRequestToCanon(req)
			},
		},
		{
			name: "openai_to_canon/tools_and_multimodal",
			run: func(input []byte) (any, error) {
				req, err := ParseOpenAIChatRequest(input)
				if err != nil {
					return nil, err
				}
				return OpenAIChatRequestToCanon(req)
			},
		},
		{
			name: "canon_to_openai/system_tools_and_multimodal",
			run: func(input []byte) (any, error) {
				var c canon.ChatRequest
				if err := json.Unmarshal(input, &c); err != nil {
					return nil, err
				}
				return CanonToOpenAIChatRequest(&c)
			},
		},
		{
			name: "claude_to_canon/merge_roles_and_tools",
			run: func(input []byte) (any, error) {
				req, err := ParseClaudeRequest(input)
				if err != nil {
					return nil, err
				}
				return ClaudeRequestToCanon(req)
			},
		},
		{
			name: "canon_to_claude/default_max_tokens_and_tools",
			run: func(input []byte) (any, error) {
				var c canon.ChatRequest
				if err := json.Unmarshal(input, &c); err != nil {
					return nil, err
				}
				return CanonToClaudeRequest(&c, DefaultMaxTokens)
			},
		},
		{
			name: "gemini_to_canon/request_tools_and_system",
			run: func(input []byte) (any, error) {
				var req dto.GeminiRequest
				if err := json.Unmarshal(input, &req); err != nil {
					return nil, err
				}
				return GeminiRequestToCanon(&req, "gemini-2.5-pro")
			},
		},
		{
			name: "gemini_to_canon/response_function_call",
			run: func(input []byte) (any, error) {
				var resp dto.GeminiResponse
				if err := json.Unmarshal(input, &resp); err != nil {
					return nil, err
				}
				return GeminiResponseToCanon(&resp, "gemini-2.5-pro")
			},
		},
		{
			name: "canon_to_gemini/tools_multimodal_and_tool_result",
			run: func(input []byte) (any, error) {
				var c canon.ChatRequest
				if err := json.Unmarshal(input, &c); err != nil {
					return nil, err
				}
				return CanonToGeminiRequest(&c)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := filepath.Join("testdata", filepath.FromSlash(tc.name))
			input, err := os.ReadFile(filepath.Join(dir, "input.json"))
			require.NoError(t, err)

			got, err := tc.run(input)
			require.NoError(t, err)

			gotBytes, err := json.MarshalIndent(got, "", "  ")
			require.NoError(t, err)
			gotBytes = append(gotBytes, '\n')

			wantPath := filepath.Join(dir, "want.json")
			if *updateGolden {
				require.NoError(t, os.WriteFile(wantPath, gotBytes, 0o644))
			}

			want, err := os.ReadFile(wantPath)
			require.NoError(t, err)
			assert.JSONEq(t, string(want), string(gotBytes))
		})
	}
}
