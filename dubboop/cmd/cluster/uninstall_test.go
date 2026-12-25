// Licensed to the Apache Software Foundation (ASF) under one or more
// contributor license agreements.  See the NOTICE file distributed with
// this work for additional information regarding copyright ownership.
// The ASF licenses this file to You under the Apache License, Version 2.0
// (the "License"); you may not use this file except in compliance with
// the License.  You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cluster

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/apache/dubbo-kubernetes/dubboop/pkg/render"
	"github.com/spf13/cobra"
)

func TestUninstallFlagsSupportFilenamesAndMergeInputs(t *testing.T) {
	dir := t.TempDir()
	opFile := filepath.Join(dir, "operator.yaml")
	if err := os.WriteFile(opFile, []byte(`
apiVersion: install.dubbo.apache.org/v1alpha1
kind: DubboOperator
metadata:
  name: custom-cp
  namespace: custom-system
spec:
  profile: default
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := &cobra.Command{Use: "uninstall"}
	args := &uninstallArgs{}
	addUninstallFlags(cmd, args)
	if err := cmd.ParseFlags([]string{"-f", opFile, "--purge", "-y"}); err != nil {
		t.Fatalf("ParseFlags() failed: %v", err)
	}
	if len(args.filenames) != 1 || args.filenames[0] != opFile {
		t.Fatalf("filenames = %v, want [%s]", args.filenames, opFile)
	}
	if !args.purge || !args.skipConfirmation {
		t.Fatalf("unexpected flags: purge=%v skipConfirmation=%v", args.purge, args.skipConfirmation)
	}

	vals, err := render.MergeInputs(args.filenames, applyFlagAliases(args.sets))
	if err != nil {
		t.Fatalf("MergeInputs() failed: %v", err)
	}
	if got := vals.GetPathString("metadata.name"); got != "custom-cp" {
		t.Fatalf("metadata.name = %q, want custom-cp", got)
	}
	if got := vals.GetPathString("metadata.namespace"); got != "custom-system" {
		t.Fatalf("metadata.namespace = %q, want custom-system", got)
	}
}
