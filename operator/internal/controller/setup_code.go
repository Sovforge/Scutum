package controller

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Scutum requires a one-time setup code for first-run setup, so whoever
// reaches a fresh instance first can't set it up. The operator runs setup
// itself: it generates the code into a Secret, gives it to the pod as
// SETUP_CODE, and sends it with its setup call.

const setupCodeKey = "setup-code"

func setupCodeSecretName(name string) string { return name + "-setup-code" }

// ensureSetupCode returns the setup code for the hub or node called name,
// creating its Secret once (an existing code is never replaced).
func ensureSetupCode(ctx context.Context, c client.Client, namespace, name string) (string, error) {
	key := types.NamespacedName{Name: setupCodeSecretName(name), Namespace: namespace}
	sec := &corev1.Secret{}
	if err := c.Get(ctx, key, sec); err == nil {
		if code := string(sec.Data[setupCodeKey]); code != "" {
			return code, nil
		}
	} else if !apierrors.IsNotFound(err) {
		return "", err
	}
	buf := make([]byte, 20)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	code := base32.StdEncoding.EncodeToString(buf)
	sec = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: key.Name, Namespace: key.Namespace,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "scutum-operator"},
		},
		Data: map[string][]byte{setupCodeKey: []byte(code)},
	}
	if err := c.Create(ctx, sec); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return ensureSetupCode(ctx, c, namespace, name)
		}
		return "", fmt.Errorf("create setup code secret: %w", err)
	}
	return code, nil
}

// setupCodeEnv is the SETUP_CODE variable for a pod, read from the Secret.
func setupCodeEnv(name string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: "SETUP_CODE",
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: setupCodeSecretName(name)},
			Key:                  setupCodeKey,
		}},
	}
}
