//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestSettingService_ChannelMonitorUserVisibleDefaultsToVisible(t *testing.T) {
	svc := NewSettingService(&settingPublicRepoStub{values: map[string]string{}}, &config.Config{})

	require.True(t, svc.GetChannelMonitorRuntime(context.Background()).UserVisible)
	public, err := svc.GetPublicSettings(context.Background())
	require.NoError(t, err)
	require.True(t, public.ChannelMonitorUserVisible)
	require.True(t, svc.parseSettings(map[string]string{}).ChannelMonitorUserVisible)

	injected, err := svc.GetPublicSettingsForInjection(context.Background())
	require.NoError(t, err)
	require.True(t, injected.(*PublicSettingsInjectionPayload).ChannelMonitorUserVisible)
}

func TestSettingService_ChannelMonitorUserVisibleOnlyExplicitFalseHides(t *testing.T) {
	for _, value := range []string{"false", "0", "off", "disabled", "FALSE"} {
		values := map[string]string{SettingKeyChannelMonitorUserVisible: value}
		svc := NewSettingService(&settingPublicRepoStub{values: values}, &config.Config{})

		require.False(t, svc.GetChannelMonitorRuntime(context.Background()).UserVisible, "value=%q", value)
		public, err := svc.GetPublicSettings(context.Background())
		require.NoError(t, err)
		require.False(t, public.ChannelMonitorUserVisible, "value=%q", value)
		require.False(t, svc.parseSettings(values).ChannelMonitorUserVisible, "value=%q", value)
	}
	for _, value := range []string{"true", "", "garbage"} {
		values := map[string]string{SettingKeyChannelMonitorUserVisible: value}
		svc := NewSettingService(&settingPublicRepoStub{values: values}, &config.Config{})
		require.True(t, svc.GetChannelMonitorRuntime(context.Background()).UserVisible, "value=%q", value)
	}
}

func TestSettingService_ChannelMonitorRuntimeFailsOpenForUserVisibility(t *testing.T) {
	var nilSvc *SettingService
	require.True(t, nilSvc.GetChannelMonitorRuntime(context.Background()).UserVisible)

	svc := NewSettingService(&settingPublicRepoStub{err: context.DeadlineExceeded}, &config.Config{})
	require.True(t, svc.GetChannelMonitorRuntime(context.Background()).UserVisible)
}
