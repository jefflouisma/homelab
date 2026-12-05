package main

import (
	"testing"

	direwolf "games-on-whales.github.io/direwolf/pkg/api/v1alpha1"
	direwolffake "games-on-whales.github.io/direwolf/pkg/generated/clientset/versioned/fake"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestActiveEmuDeckSessions(t *testing.T) {
	const namespace = "house"
	ctx := t.Context()
	sessions := direwolffake.NewSimpleClientset(&direwolf.Session{
		ObjectMeta: metav1.ObjectMeta{Name: "other-game", Namespace: namespace},
		Spec:       direwolf.SessionSpec{GameReference: direwolf.GameReference{Name: "game-recompile"}},
	}).DirewolfV1alpha1().Sessions(namespace)
	pods := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "other-worker", Namespace: namespace, Labels: map[string]string{"direwolf/app": "game-recompile"}},
	}).CoreV1().Pods(namespace)

	active, err := activeEmuDeckSessions(ctx, sessions, pods)
	require.NoError(t, err)
	require.Zero(t, active, "another app's stream must not block package updates")

	_, err = sessions.Create(ctx, &direwolf.Session{
		ObjectMeta: metav1.ObjectMeta{Name: "emudeck-starting", Namespace: namespace},
		Spec:       direwolf.SessionSpec{GameReference: direwolf.GameReference{Name: "emudeck"}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	active, err = activeEmuDeckSessions(ctx, sessions, pods)
	require.NoError(t, err)
	require.Equal(t, 1, active, "an EmuDeck session must block activation before its pod exists")

	err = sessions.Delete(ctx, "emudeck-starting", metav1.DeleteOptions{})
	require.NoError(t, err)
	now := metav1.Now()
	_, err = pods.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "emudeck-ending", Namespace: namespace, DeletionTimestamp: &now,
			Labels: map[string]string{"direwolf/app": "emudeck"},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	active, err = activeEmuDeckSessions(ctx, sessions, pods)
	require.NoError(t, err)
	require.Equal(t, 1, active, "an EmuDeck pod must block activation until it is gone")
}
