// Copyright 2023 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package askpass is designed to be used in the askpass sidecar
// to provide GSA authentication services.
package askpass

import (
	"fmt"
	"net/http"

	"github.com/GoogleContainerTools/config-sync/pkg/auth"
	"k8s.io/klog/v2"
)

// fetchTokenErrorMessage is the generic error returned to the caller when the
// token cannot be fetched. The underlying error is only logged.
const fetchTokenErrorMessage = "failed to fetch credentials"

// Server contains server wide state and settings for the askpass sidecar
type Server struct {
	Email              string
	CredentialProvider auth.CredentialProvider
}

// GitAskPassHandler handles credential requests, fetching a valid auth token
// from the credential manager and writing it to the response.
//
// The underlying Credentials abstraction handles caching the auth token until
// it expires, minus the EarlyTokenRefresh duration.
func (aps *Server) GitAskPassHandler(w http.ResponseWriter, r *http.Request) {
	klog.Infof("handling new askpass request from host: %s", r.Host)

	token, err := auth.FetchToken(r.Context(), aps.CredentialProvider)
	if err != nil {
		// Log the details server-side only. The error from the token exchange
		// may contain details about the credential configuration, which must
		// not be returned to the caller.
		klog.Errorf("failed to fetch askpass token: %v", err)
		http.Error(w, fetchTokenErrorMessage, http.StatusInternalServerError)
		return
	}

	// write the username and password (aka token) to the response
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprintf(w, "username=%s\npassword=%s", aps.Email, token.Value); err != nil {
		// The status and part of the body may already have been sent, so
		// just log the error.
		klog.Errorf("failed to write askpass response: %v", err)
	}
}
