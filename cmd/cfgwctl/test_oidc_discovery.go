// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package main

import (
	"fmt"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/spf13/cobra"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newTestOIDCDiscoveryCmd() *cobra.Command {
	var (
		issuer     string
		audience   string
		kubeconfig string
	)

	cmd := &cobra.Command{
		Use:   "oidc-discovery",
		Short: "Verify Kubernetes API server OIDC discovery with a default ServiceAccount token",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if audience == "" {
				audience = issuer
			}

			clientset, err := buildClientset(kubeconfig)
			if err != nil {
				return err
			}

			const (
				namespace          = "default"
				serviceAccountName = "default"
			)
			tokenRequest, err := clientset.CoreV1().ServiceAccounts(namespace).CreateToken(
				ctx,
				serviceAccountName,
				&authenticationv1.TokenRequest{
					Spec: authenticationv1.TokenRequestSpec{
						Audiences: []string{audience},
					},
				},
				metav1.CreateOptions{},
			)
			if err != nil {
				return fmt.Errorf("creating ServiceAccount token: %w", err)
			}
			rawToken := tokenRequest.Status.Token
			if rawToken == "" {
				return fmt.Errorf("ServiceAccount token request returned an empty token")
			}

			provider, err := oidc.NewProvider(ctx, issuer)
			if err != nil {
				return fmt.Errorf("creating OIDC provider for %q: %w", issuer, err)
			}
			verifier := provider.Verifier(&oidc.Config{ClientID: audience})
			idToken, err := verifier.Verify(ctx, rawToken)
			if err != nil {
				return fmt.Errorf("verifying ServiceAccount token with OIDC provider: %w", err)
			}

			expectedSubject := fmt.Sprintf("system:serviceaccount:%s:%s", namespace, serviceAccountName)
			if idToken.Subject != expectedSubject {
				return fmt.Errorf("unexpected token subject %q, expected %q", idToken.Subject, expectedSubject)
			}

			fmt.Printf("OIDC discovery verification PASSED: issuer=%s subject=%s\n", idToken.Issuer, idToken.Subject)
			return nil
		},
	}

	cmd.Flags().StringVar(&issuer, "issuer", "", "OIDC issuer URL (required)")
	cmd.Flags().StringVar(&audience, "audience", "", "token audience and OIDC client ID (defaults to issuer)")
	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", "kubeconfig path (optional)")
	cobra.CheckErr(cmd.MarkFlagRequired("issuer"))

	return cmd
}
