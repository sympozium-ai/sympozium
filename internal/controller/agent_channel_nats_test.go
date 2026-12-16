package controller

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
)

func envByName(env []corev1.EnvVar, name string) (corev1.EnvVar, bool) {
	for _, e := range env {
		if e.Name == name {
			return e, true
		}
	}
	return corev1.EnvVar{}, false
}

func TestChannelNATSCredentialsAreAgentOwnedAndInjected(t *testing.T) {
	t.Setenv("NATS_CHANNEL_USERNAME", "sympozium-channel")
	t.Setenv("NATS_CHANNEL_PASSWORD", "test-channel-password")

	agent := &sympoziumv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cost-analyzer",
			Namespace: "default",
			UID:       types.UID("agent-uid-1"),
		},
		Spec: sympoziumv1alpha1.AgentSpec{
			Channels: []sympoziumv1alpha1.ChannelSpec{
				{
					Type:      "discord",
					ConfigRef: sympoziumv1alpha1.SecretRef{Secret: "discord-bot-secret"},
				},
			},
		},
	}
	botSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "discord-bot-secret", Namespace: "default"},
		Data:       map[string][]byte{"DISCORD_BOT_TOKEN": []byte("tok")},
	}

	r, cl := newInstanceTestReconciler(t, agent, botSecret)
	if err := r.reconcileChannels(context.Background(), agent); err != nil {
		t.Fatalf("reconcileChannels: %v", err)
	}

	wantSecretName := channelNATSSecretName(agent)
	var secret corev1.Secret
	if err := cl.Get(context.Background(), types.NamespacedName{Name: wantSecretName, Namespace: "default"}, &secret); err != nil {
		t.Fatalf("get channel NATS secret %q: %v", wantSecretName, err)
	}
	if string(secret.Data["username"]) != "sympozium-channel" || string(secret.Data["password"]) != "test-channel-password" {
		t.Fatalf("channel NATS secret data = %#v", secret.Data)
	}
	if len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0].UID != agent.UID {
		t.Fatalf("channel NATS secret owner = %#v, want Agent %s", secret.OwnerReferences, agent.UID)
	}

	var deploy appsv1.Deployment
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "cost-analyzer-channel-discord", Namespace: "default"}, &deploy); err != nil {
		t.Fatalf("get channel deployment: %v", err)
	}
	c := channelContainer(&deploy.Spec.Template.Spec)
	if c == nil {
		t.Fatal("channel container not found")
	}
	for _, tc := range []struct {
		envName string
		key     string
	}{
		{"NATS_USERNAME", "username"},
		{"NATS_PASSWORD", "password"},
	} {
		ev, ok := envByName(c.Env, tc.envName)
		if !ok {
			t.Fatalf("channel container missing %s", tc.envName)
		}
		if ev.Value != "" {
			t.Errorf("%s must come from SecretKeyRef, not literal Value %q", tc.envName, ev.Value)
		}
		if ev.ValueFrom == nil || ev.ValueFrom.SecretKeyRef == nil {
			t.Fatalf("%s missing SecretKeyRef", tc.envName)
		}
		if ev.ValueFrom.SecretKeyRef.Name != wantSecretName || ev.ValueFrom.SecretKeyRef.Key != tc.key {
			t.Errorf("%s ref = %s/%s, want %s/%s",
				tc.envName, ev.ValueFrom.SecretKeyRef.Name, ev.ValueFrom.SecretKeyRef.Key, wantSecretName, tc.key)
		}
	}

	// Rotating the controller's channel password updates the Agent-owned Secret.
	t.Setenv("NATS_CHANNEL_PASSWORD", "rotated-channel-password")
	if err := r.ensureChannelNATSCredentials(context.Background(), agent); err != nil {
		t.Fatalf("ensureChannelNATSCredentials rotation: %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: wantSecretName, Namespace: "default"}, &secret); err != nil {
		t.Fatalf("get rotated secret: %v", err)
	}
	if string(secret.Data["password"]) != "rotated-channel-password" {
		t.Fatalf("rotated password = %q, want rotated-channel-password", string(secret.Data["password"]))
	}
}

func TestChannelNATSCredentialsOmittedWhenDisabled(t *testing.T) {
	// Even when the controller has control-plane and bridge credentials
	// (e.g. an existingSecret that omits channel-password), channel pods must
	// not receive control-plane or bridge credentials.
	t.Setenv("NATS_USERNAME", "sympozium-control")
	t.Setenv("NATS_PASSWORD", "test-control-password")
	t.Setenv("NATS_BRIDGE_USERNAME", "sympozium-bridge")
	t.Setenv("NATS_BRIDGE_PASSWORD", "test-bridge-password")
	t.Setenv("NATS_CHANNEL_USERNAME", "")
	t.Setenv("NATS_CHANNEL_PASSWORD", "")

	agent := &sympoziumv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "no-auth-agent",
			Namespace: "default",
			UID:       types.UID("agent-uid-2"),
		},
		Spec: sympoziumv1alpha1.AgentSpec{
			Channels: []sympoziumv1alpha1.ChannelSpec{
				{
					Type:      "discord",
					ConfigRef: sympoziumv1alpha1.SecretRef{Secret: "discord-bot-secret"},
				},
			},
		},
	}
	botSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "discord-bot-secret", Namespace: "default"},
	}

	r, cl := newInstanceTestReconciler(t, agent, botSecret)
	if err := r.reconcileChannels(context.Background(), agent); err != nil {
		t.Fatalf("reconcileChannels: %v", err)
	}

	var secret corev1.Secret
	err := cl.Get(context.Background(), types.NamespacedName{Name: channelNATSSecretName(agent), Namespace: "default"}, &secret)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected no channel NATS secret when auth disabled, got err=%v", err)
	}

	var deploy appsv1.Deployment
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "no-auth-agent-channel-discord", Namespace: "default"}, &deploy); err != nil {
		t.Fatalf("get channel deployment: %v", err)
	}
	c := channelContainer(&deploy.Spec.Template.Spec)
	for _, name := range []string{"NATS_USERNAME", "NATS_PASSWORD"} {
		if _, ok := envByName(c.Env, name); ok {
			t.Errorf("channel container unexpectedly received %s when channel auth is disabled", name)
		}
	}
}

func TestSyncChannelDeployment_UpdatesOldImageAndNATSEnv(t *testing.T) {
	t.Setenv("SYMPOZIUM_IMAGE_REGISTRY", "")
	agent := &sympoziumv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "existing-agent",
			Namespace: "team-a",
			UID:       types.UID("agent-uid-3"),
		},
		Spec: sympoziumv1alpha1.AgentSpec{
			Channels: []sympoziumv1alpha1.ChannelSpec{
				{
					Type:      "discord",
					ConfigRef: sympoziumv1alpha1.SecretRef{Secret: "discord-bot-secret"},
				},
			},
		},
	}
	botSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "discord-bot-secret", Namespace: "team-a"},
	}
	preUpgradeDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "existing-agent-channel-discord", Namespace: "team-a"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "sidecar",
							Image: "example.invalid/sidecar:1.0.0",
						},
						{
							Name:  "channel",
							Image: "ghcr.io/sympozium-ai/sympozium/channel-discord:0.10.46",
							Env: []corev1.EnvVar{
								{Name: "INSTANCE_NAME", Value: "existing-agent"},
								{Name: "EVENT_BUS_URL", Value: "nats://nats.sympozium-system.svc:4222"},
							},
						},
					},
				},
			},
		},
	}

	r, cl := newInstanceTestReconciler(t, agent, botSecret, preUpgradeDeploy)
	r.ImageTag = "0.10.62"

	// 1. Upgrade with auth enabled: existing Deployment on an old tag gets both the
	// matching release image and NATS_USERNAME/NATS_PASSWORD in the same step,
	// without clobbering existing env or sidecar containers.
	t.Setenv("NATS_CHANNEL_USERNAME", "sympozium-channel")
	t.Setenv("NATS_CHANNEL_PASSWORD", "pw-1")
	if err := r.reconcileChannels(context.Background(), agent); err != nil {
		t.Fatalf("reconcileChannels (enable auth + upgrade image): %v", err)
	}

	var got appsv1.Deployment
	if err := cl.Get(context.Background(), types.NamespacedName{Name: preUpgradeDeploy.Name, Namespace: "team-a"}, &got); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	c := channelContainer(&got.Spec.Template.Spec)
	wantImage := "ghcr.io/sympozium-ai/sympozium/channel-discord:0.10.62"
	if c.Image != wantImage {
		t.Fatalf("channel container image = %q, want %q", c.Image, wantImage)
	}
	if got.Spec.Template.Spec.Containers[0].Image != "example.invalid/sidecar:1.0.0" {
		t.Errorf("sidecar container image clobbered: %q", got.Spec.Template.Spec.Containers[0].Image)
	}
	if _, ok := envByName(c.Env, "NATS_USERNAME"); !ok {
		t.Fatal("existing channel Deployment did not receive NATS_USERNAME")
	}
	if _, ok := envByName(c.Env, "NATS_PASSWORD"); !ok {
		t.Fatal("existing channel Deployment did not receive NATS_PASSWORD")
	}
	if ev, ok := envByName(c.Env, "EVENT_BUS_URL"); !ok || ev.Value != "nats://nats.sympozium-system.svc:4222" {
		t.Errorf("EVENT_BUS_URL clobbered: %+v", ev)
	}

	// 2. Steady-state reconcile does not mutate the Deployment (ResourceVersion unchanged).
	rv := got.ResourceVersion
	if err := r.reconcileChannels(context.Background(), agent); err != nil {
		t.Fatalf("reconcileChannels (steady state): %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: preUpgradeDeploy.Name, Namespace: "team-a"}, &got); err != nil {
		t.Fatalf("get deployment after steady state: %v", err)
	}
	if got.ResourceVersion != rv {
		t.Errorf("steady-state reconcile wrote Deployment (rv %s -> %s)", rv, got.ResourceVersion)
	}

	// 3. Subsequent controller tag/registry bump updates the image even when NATS env is unchanged.
	t.Setenv("SYMPOZIUM_IMAGE_REGISTRY", "registry.example/sympozium")
	r.ImageTag = "v0.10.63"
	if err := r.reconcileChannels(context.Background(), agent); err != nil {
		t.Fatalf("reconcileChannels (image bump only): %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: preUpgradeDeploy.Name, Namespace: "team-a"}, &got); err != nil {
		t.Fatalf("get deployment after image bump: %v", err)
	}
	c = channelContainer(&got.Spec.Template.Spec)
	if want := "registry.example/sympozium/channel-discord:v0.10.63"; c.Image != want {
		t.Errorf("channel image after bump = %q, want %q", c.Image, want)
	}

	// 4. Auth disabled: NATS_USERNAME/NATS_PASSWORD are removed cleanly while image and other env vars survive.
	t.Setenv("NATS_CHANNEL_USERNAME", "")
	t.Setenv("NATS_CHANNEL_PASSWORD", "")
	if err := r.reconcileChannels(context.Background(), agent); err != nil {
		t.Fatalf("reconcileChannels (disable auth): %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: preUpgradeDeploy.Name, Namespace: "team-a"}, &got); err != nil {
		t.Fatalf("get deployment after disable: %v", err)
	}
	c = channelContainer(&got.Spec.Template.Spec)
	for _, name := range []string{"NATS_USERNAME", "NATS_PASSWORD"} {
		if _, ok := envByName(c.Env, name); ok {
			t.Errorf("%s was not removed when auth was disabled", name)
		}
	}
	if _, ok := envByName(c.Env, "INSTANCE_NAME"); !ok {
		t.Error("INSTANCE_NAME was clobbered when removing NATS env vars")
	}
}

func TestSyncChannelDeployment_UpdatesOldImageWithoutChannelAuth(t *testing.T) {
	// Simulates upgrading a cluster that uses nats.auth.existingSecret without
	// channel-password: the controller has control/bridge credentials only, so
	// channel auth stays disabled while the pre-upgrade channel Deployment still
	// rolls from the old tag to the controller's release tag.
	t.Setenv("SYMPOZIUM_IMAGE_REGISTRY", "")
	t.Setenv("NATS_USERNAME", "sympozium-control")
	t.Setenv("NATS_PASSWORD", "test-control-password")
	t.Setenv("NATS_BRIDGE_USERNAME", "sympozium-bridge")
	t.Setenv("NATS_BRIDGE_PASSWORD", "test-bridge-password")
	t.Setenv("NATS_CHANNEL_USERNAME", "")
	t.Setenv("NATS_CHANNEL_PASSWORD", "")

	agent := &sympoziumv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "legacy-existing-secret-agent",
			Namespace: "default",
			UID:       types.UID("agent-uid-4"),
		},
		Spec: sympoziumv1alpha1.AgentSpec{
			Channels: []sympoziumv1alpha1.ChannelSpec{
				{
					Type:      "discord",
					ConfigRef: sympoziumv1alpha1.SecretRef{Secret: "discord-bot-secret"},
				},
			},
		},
	}
	botSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "discord-bot-secret", Namespace: "default"},
	}
	oldDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-existing-secret-agent-channel-discord", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "channel",
							Image: "ghcr.io/sympozium-ai/sympozium/channel-discord:0.10.46",
						},
					},
				},
			},
		},
	}

	r, cl := newInstanceTestReconciler(t, agent, botSecret, oldDeploy)
	r.ImageTag = "0.10.62"
	if err := r.reconcileChannels(context.Background(), agent); err != nil {
		t.Fatalf("reconcileChannels: %v", err)
	}

	var got appsv1.Deployment
	if err := cl.Get(context.Background(), types.NamespacedName{Name: oldDeploy.Name, Namespace: "default"}, &got); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	c := channelContainer(&got.Spec.Template.Spec)
	if want := "ghcr.io/sympozium-ai/sympozium/channel-discord:0.10.62"; c.Image != want {
		t.Fatalf("channel image = %q, want %q", c.Image, want)
	}
	for _, name := range []string{"NATS_USERNAME", "NATS_PASSWORD"} {
		if _, ok := envByName(c.Env, name); ok {
			t.Errorf("channel container unexpectedly received %s without channel-password", name)
		}
	}
	var secret corev1.Secret
	if err := cl.Get(context.Background(), types.NamespacedName{Name: channelNATSSecretName(agent), Namespace: "default"}, &secret); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no channel NATS secret without channel-password, got err=%v", err)
	}
}

func TestChannelNATSSecretNameTruncation(t *testing.T) {
	short := &sympoziumv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "my-agent"}}
	if got := channelNATSSecretName(short); got != "my-agent-channel-nats" {
		t.Errorf("short name = %q, want my-agent-channel-nats", got)
	}

	longName := strings.Repeat("a", 63)
	long := &sympoziumv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: longName}}
	got := channelNATSSecretName(long)
	if len(got) > maxChannelNATSSecretNameLen {
		t.Fatalf("truncated secret name length = %d > %d (%q)", len(got), maxChannelNATSSecretNameLen, got)
	}
	if !strings.HasSuffix(got, channelNATSSecretSuffix) {
		t.Errorf("truncated secret name %q missing suffix %q", got, channelNATSSecretSuffix)
	}
	if got != channelNATSSecretName(long) {
		t.Error("channelNATSSecretName must be deterministic")
	}
}
