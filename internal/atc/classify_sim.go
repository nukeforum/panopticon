//go:build atcsim

package atc

import (
	"bufio"
	"encoding/json"
	"io"
)

// classifyAll answers, for each {"command", "cwd"} or {"path"} line on in, how the hook
// would classify it. The equivalence harness compares the answers with the original's.
func (e *Env) classifyAll(in io.Reader, out io.Writer) error {
	reader := bufio.NewReaderSize(in, 1<<20)
	writer := bufio.NewWriter(out)
	defer writer.Flush()
	decoder := json.NewDecoder(reader)
	keys := func(k keyed) []string { return append([]string{}, k.keys...) }
	for {
		var given struct {
			Command string  `json:"command"`
			Cwd     string  `json:"cwd"`
			Path    *string `json:"path"`
		}
		if err := decoder.Decode(&given); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		var answer any
		if given.Path != nil {
			answer = keys(e.worktreeKeys(*given.Path))
		} else {
			command := stripHeredocs(given.Command)
			isBuild, wrapper := e.runsGradle(command, given.Cwd)
			serials, driving, unscoped := e.deviceTargets(command, given.Cwd)
			words := [][]any{}
			for _, simple := range firstWords(command) {
				words = append(words, []any{simple.word, append([]string{}, simple.args...)})
			}
			answer = map[string]any{
				"words": words, "build": isBuild, "wrapper": wrapper, "module": e.moduleBuild(command, given.Cwd),
				"git": gitWriteRE.MatchString(command), "adb": adbRE.MatchString(command),
				"worktrees": [][]string{keys(e.worktreeKeys(command)), keys(e.worktreeKeys(wrapper)), keys(e.worktreeKeys(given.Cwd))},
				"serials":   sortedKeys(serials), "driving": driving, "unscoped": unscoped,
			}
		}
		data, err := json.Marshal(answer)
		if err != nil {
			return err
		}
		writer.Write(data)
		writer.WriteByte('\n')
	}
}

func init() {
	extraCommands["classify"] = func(e *Env, in io.Reader, out io.Writer) error { return e.classifyAll(in, out) }
}
