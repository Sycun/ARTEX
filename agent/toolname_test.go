package agent

import actool "github.com/Autumn-27/norma/tool"

func toolNameSet(tools []actool.CoreTool) map[string]bool {
	out := map[string]bool{}
	for _, tool := range tools {
		out[tool.Name()] = true
	}
	return out
}
