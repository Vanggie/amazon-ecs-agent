//go:build windows
// +build windows

// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//	http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package hostsfile

import "os"

// lockExclusive is a no-op on Windows.
//
// This package only exists to serve Service Connect, which is Linux-only (see
// manager_other.go, where every entry point returns an error). The file is
// compiled for Windows solely because the serviceconnect package that references
// it is, so no locking is needed here.
func lockExclusive(f *os.File) (unlock func(), err error) {
	return func() {}, nil
}
