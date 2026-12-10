// Copyright (C) 2026 The OpenEverest Contributors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package user contains the schema-bearing types for initial MariaDB credentials.
//
// +k8s:openapi-gen=true
package user

// UserSecretData describes the keys accepted in spec.userSecretRef.
type UserSecretData struct {
	Password     string `json:"password"`
	RootPassword string `json:"root-password,omitempty"`
}
