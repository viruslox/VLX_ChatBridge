package install

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

func findConfigDir(sourceDir string) string {
	candidates := []string{}
	if sourceDir != "" {
		candidates = append(candidates,
			filepath.Join(sourceDir, "config"),
			filepath.Join(filepath.Dir(sourceDir), "config"),
		)
	}
	if exePath, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
			exePath = resolved
		}
		exeDir := filepath.Dir(exePath)
		candidates = append(candidates,
			filepath.Join(exeDir, "config"),
			filepath.Join(filepath.Dir(exeDir), "config"),
		)
	}
	candidates = append(candidates, "config")

	for _, dir := range candidates {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	return "config"
}

func handleConfigurationFiles(sourceDir, etcDir string) {
	fmt.Println("Processing configuration templates...")
	configDir := findConfigDir(sourceDir)

	err := filepath.WalkDir(configDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".template") {
			targetName := strings.TrimSuffix(d.Name(), ".template")
			targetPath := filepath.Join(etcDir, targetName)

			if _, err := os.Stat(targetPath); os.IsNotExist(err) {
				if err := copyFile(path, targetPath, 0600); err != nil {
					log.Printf("Failed to copy template %s to %s: %v", path, targetPath, err)
				} else {
					fmt.Printf("Copied %s to %s\n", d.Name(), targetPath)
				}
			} else {
				fmt.Printf("Merging %s with existing %s\n", d.Name(), targetPath)
				if err := mergeYamlConfig(targetPath, path); err != nil {
					log.Printf("Failed to merge config %s: %v", targetPath, err)
				}
			}
		}
		return nil
	})

	if err != nil {
		if os.IsNotExist(err) {
			log.Printf("Config directory %s not found, skipping template processing", configDir)
		} else {
			log.Printf("Error processing config directory: %v", err)
		}
	}
}

// writeFileAtomic writes data to path via a sibling temp file + atomic rename,
// tightening overly permissive modes down to defaultPerm when upgrading existing files.
func writeFileAtomic(path string, data []byte, defaultPerm os.FileMode) error {
	perm := defaultPerm
	if info, err := os.Stat(path); err == nil {
		if narrowed := info.Mode().Perm() & defaultPerm; narrowed != 0 {
			perm = narrowed
		}
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".vlx-cfg-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func extractKeyValKey(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", false
	}
	idx := strings.IndexByte(trimmed, '=')
	if idx <= 0 {
		return "", false
	}
	key := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(trimmed[:idx]), "export "))
	if key == "" || strings.ContainsAny(key, " \t:") {
		return "", false
	}
	return key, true
}

// mergeKeyValueContent reconstructs a KEY=VALUE settings file following the
// exact structure, comments, and key ordering of templateStr:
// - Existing user key lines are preserved verbatim (never overwritten).
// - Missing keys from templateStr are inserted at their exact template position.
// - Obsolete keys no longer in templateStr are removed.
func mergeKeyValueContent(templateStr, targetStr string) string {
	targetLines := strings.Split(strings.ReplaceAll(targetStr, "\r\n", "\n"), "\n")
	userLinesByKey := make(map[string]string)
	for _, l := range targetLines {
		if key, ok := extractKeyValKey(l); ok {
			if _, exists := userLinesByKey[key]; !exists {
				userLinesByKey[key] = l
			}
		}
	}

	tmplLines := strings.Split(strings.ReplaceAll(templateStr, "\r\n", "\n"), "\n")
	outLines := make([]string, 0, len(tmplLines))
	for _, l := range tmplLines {
		if key, ok := extractKeyValKey(l); ok {
			if userLine, exists := userLinesByKey[key]; exists {
				outLines = append(outLines, userLine)
			} else {
				outLines = append(outLines, l)
			}
		} else {
			outLines = append(outLines, l)
		}
	}

	res := strings.Join(outLines, "\n")
	if !strings.HasSuffix(res, "\n") {
		res += "\n"
	}
	return res
}

func mergeYamlConfig(existingPath, templatePath string) error {
	existingData, err := os.ReadFile(existingPath)
	if err != nil {
		return err
	}
	templateData, err := os.ReadFile(templatePath)
	if err != nil {
		return err
	}

	// Detect KEY=VALUE format (e.g. frontend.settings.template)
	hasKeyVal := false
	for _, l := range strings.Split(string(templateData), "\n") {
		if _, ok := extractKeyValKey(l); ok {
			hasKeyVal = true
			break
		}
	}
	if hasKeyVal {
		merged := mergeKeyValueContent(string(templateData), string(existingData))
		return writeFileAtomic(existingPath, []byte(merged), 0600)
	}

	var existingNode yaml.Node
	var templateNode yaml.Node

	if err := yaml.Unmarshal(existingData, &existingNode); err != nil {
		return err
	}
	if err := yaml.Unmarshal(templateData, &templateNode); err != nil {
		return err
	}

	if len(existingNode.Content) == 0 || len(templateNode.Content) == 0 {
		return nil
	}
	if existingNode.Content[0].Kind != yaml.MappingNode || templateNode.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	if existingNode.HeadComment == "" {
		existingNode.HeadComment = templateNode.HeadComment
	}
	if existingNode.Content[0].HeadComment == "" {
		existingNode.Content[0].HeadComment = templateNode.Content[0].HeadComment
	}
	mergeNodes(existingNode.Content[0], templateNode.Content[0])

	outData, err := yaml.Marshal(&existingNode)
	if err != nil {
		return err
	}

	return writeFileAtomic(existingPath, outData, 0600)
}

// mergeNodes synchronizes dst MappingNode against src (template) MappingNode:
// - Orders all keys to match the template
// - Inserts missing keys at their exact template position
// - Never overwrites existing user scalar/sequence values
// - Preserves user comments when present, otherwise adopts template comments
// - Prunes obsolete keys that no longer exist in the template
func mergeNodes(dst, src *yaml.Node) {
	if dst.Kind != yaml.MappingNode || src.Kind != yaml.MappingNode {
		return
	}
	if len(src.Content) == 0 {
		return
	}

	dstMap := make(map[string]int, len(dst.Content)/2)
	for j := 0; j+1 < len(dst.Content); j += 2 {
		dstMap[dst.Content[j].Value] = j
	}

	newContent := make([]*yaml.Node, 0, len(src.Content))
	for i := 0; i+1 < len(src.Content); i += 2 {
		srcKeyNode := src.Content[i]
		srcVal := src.Content[i+1]

		if j, found := dstMap[srcKeyNode.Value]; found {
			dstKeyNode := dst.Content[j]
			dstVal := dst.Content[j+1]

			if dstKeyNode.HeadComment == "" && srcKeyNode.HeadComment != "" {
				dstKeyNode.HeadComment = srcKeyNode.HeadComment
			}
			if dstKeyNode.LineComment == "" && srcKeyNode.LineComment != "" {
				dstKeyNode.LineComment = srcKeyNode.LineComment
			}
			if dstKeyNode.FootComment == "" && srcKeyNode.FootComment != "" {
				dstKeyNode.FootComment = srcKeyNode.FootComment
			}

			if dstVal.Kind == yaml.MappingNode && srcVal.Kind == yaml.MappingNode {
				mergeNodes(dstVal, srcVal)
			} else if dstVal.LineComment == "" && srcVal.LineComment != "" {
				dstVal.LineComment = srcVal.LineComment
			}
			newContent = append(newContent, dstKeyNode, dstVal)
		} else {
			newContent = append(newContent, srcKeyNode, srcVal)
		}
	}
	dst.Content = newContent
}
