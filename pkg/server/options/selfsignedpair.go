/*
Copyright 2026 The kcp Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package options

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	genericapiserveroptions "k8s.io/apiserver/pkg/server/options"
	"k8s.io/klog/v2"
)

// setAsideUnfinishedSelfSignedPair moves the serving certificate pair that
// kcp generates itself in its root directory out of the way when the files
// there are an unfinished generation: one of the two missing, or contents
// that do not form a key pair. MaybeDefaultWithSelfSignedCerts writes the
// certificate and then the key, each in place, and refuses a half pair for
// ever; with it set aside the pair is generated again. Each file is renamed to
// <name>.unfinished-<unix nanos> in the same directory, never deleted. A pair
// named by --tls-cert-file or --tls-private-key-file, or kept in another
// --cert-dir, is never touched, nor is anything when no pair would be
// generated, and a file that cannot be read is an error.
func setAsideUnfinishedSelfSignedPair(ctx context.Context, s *genericapiserveroptions.SecureServingOptions, rootDir string) error {
	if s == nil || (s.BindPort == 0 && s.Listener == nil) {
		return nil
	}
	if len(s.ServerCert.CertKey.CertFile) != 0 || len(s.ServerCert.CertKey.KeyFile) != 0 || len(s.ServerCert.PairName) == 0 {
		return nil
	}
	root, err := filepath.Abs(rootDir)
	if err != nil {
		return fmt.Errorf("checking the self-signed serving pair: %w", err)
	}
	dir, err := filepath.Abs(s.ServerCert.CertDirectory)
	if err != nil {
		return fmt.Errorf("checking the self-signed serving pair: %w", err)
	}
	if filepath.Clean(dir) != filepath.Clean(root) {
		return nil
	}
	certFile := filepath.Join(dir, s.ServerCert.PairName+".crt")
	keyFile := filepath.Join(dir, s.ServerCert.PairName+".key")
	certPEM, certErr := os.ReadFile(certFile)
	keyPEM, keyErr := os.ReadFile(keyFile)
	certMissing := errors.Is(certErr, fs.ErrNotExist)
	keyMissing := errors.Is(keyErr, fs.ErrNotExist)
	if certMissing && keyMissing {
		return nil
	}
	if certErr != nil && !certMissing {
		return fmt.Errorf("checking the self-signed serving pair: %w", certErr)
	}
	if keyErr != nil && !keyMissing {
		return fmt.Errorf("checking the self-signed serving pair: %w", keyErr)
	}
	var reason string
	switch {
	case certMissing:
		reason = certFile + " is missing"
	case keyMissing:
		reason = keyFile + " is missing"
	default:
		_, err := tls.X509KeyPair(certPEM, keyPEM)
		if err == nil {
			return nil
		}
		reason = err.Error()
	}
	logger := klog.FromContext(ctx)
	for _, f := range []string{certFile, keyFile} {
		if _, err := os.Lstat(f); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return fmt.Errorf("checking the self-signed serving pair: %w", err)
		}
		aside, err := asideName(f)
		if err != nil {
			return fmt.Errorf("checking the self-signed serving pair: %w", err)
		}
		if err := os.Rename(f, aside); err != nil {
			return fmt.Errorf("checking the self-signed serving pair: %w", err)
		}
		logger.Info("set aside a file of an unfinished self-signed serving pair; the pair is generated again", "reason", reason, "file", f, "aside", aside)
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("checking the self-signed serving pair: %w", err)
	}
	return nil
}

func asideName(path string) (string, error) {
	for nanos := time.Now().UnixNano(); ; nanos++ {
		aside := fmt.Sprintf("%s.unfinished-%d", path, nanos)
		if _, err := os.Lstat(aside); errors.Is(err, fs.ErrNotExist) {
			return aside, nil
		} else if err != nil {
			return "", err
		}
	}
}
