// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package opensearch

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setStaticAWSEnv gives the default AWS credential chain static credentials
// and no region, profile or shared files, so tests never read the
// developer's AWS settings or reach the network.
func setStaticAWSEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_SESSION_TOKEN", "token")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", t.TempDir()+"/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", t.TempDir()+"/credentials")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", "")
	t.Setenv("AWS_ROLE_ARN", "")
}

func TestAWSSignerSignRequest(t *testing.T) {
	t.Run("hashes the body and keeps it readable", func(t *testing.T) {
		s := &awsSigner{
			credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}, nil
			}),
			region: "us-west-2",
			signer: v4.NewSigner(),
		}
		req, err := http.NewRequest(http.MethodPost, "https://example.com/resources/_search", strings.NewReader(`{"size":0}`))
		require.NoError(t, err)

		require.NoError(t, s.SignRequest(req))

		// sha256 of {"size":0}
		assert.Equal(t, "8692dd0b13a01d48f9b7f36a046a773b769b06bc0b54eac0413aaf1e162a8acb", req.Header.Get("X-Amz-Content-Sha256"))
		assert.Contains(t, req.Header.Get("Authorization"), "/us-west-2/es/aws4_request")
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		assert.Equal(t, `{"size":0}`, string(body))
	})

	t.Run("stops waiting for credentials when the request context ends", func(t *testing.T) {
		s := &awsSigner{
			credentials: aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
				<-ctx.Done()
				return aws.Credentials{}, ctx.Err()
			}),
			region: "us-west-2",
			signer: v4.NewSigner(),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/", nil)
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() { done <- s.SignRequest(req) }()

		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(5 * time.Second):
			t.Fatal("SignRequest did not return after the request deadline")
		}
	})
}
