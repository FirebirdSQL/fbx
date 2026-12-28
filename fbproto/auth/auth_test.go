package auth

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkNewAuthManagerColdConnect(b *testing.B) {
	pluginConfig := PluginConfig{User: "sysdba", Password: "masterkey"}
	b.ReportAllocs()
	for b.Loop() {
		m, err := NewAuthManager(pluginConfig, nil)
		if err != nil {
			b.Fatal(err)
		}
		if m.BeginHandshake() == nil {
			b.Fatal("empty handshake")
		}
	}
}

func BenchmarkAuthManagerFallbackSrp(b *testing.B) {
	pluginConfig := PluginConfig{User: "sysdba", Password: "masterkey"}
	b.ReportAllocs()
	for b.Loop() {
		m, err := NewAuthManager(pluginConfig, nil)
		if err != nil {
			b.Fatal(err)
		}
		if m.BeginHandshake() == nil {
			b.Fatal("empty handshake")
		}
		if _, err = m.SetCurrentPlugin("Srp"); err != nil {
			b.Fatal(err)
		}
		if _, err = m.HandleServerChallenge("Srp", nil); err != nil {
			b.Fatal(err)
		}
	}
}

func TestNewAuthManagerDoesNotGenerateSrpKeys(t *testing.T) {
	m, err := NewAuthManager(PluginConfig{User: "user", Password: "secret"}, nil)
	require.NoError(t, err)

	for _, plugin := range m.plugins {
		srp, ok := plugin.(*SrpAuthPlugin)
		if !ok {
			continue
		}
		require.Nil(t, srp.ClientPublic, srp.Name())
		require.Nil(t, srp.ClientSecret, srp.Name())
	}

	require.NotNil(t, m.BeginHandshake())
	first := m.plugins[0].(*SrpAuthPlugin)
	require.Equal(t, "Srp256", first.Name())
	require.NotNil(t, first.ClientPublic)
	require.NotNil(t, first.ClientSecret)

	for _, plugin := range m.plugins[1:] {
		srp, ok := plugin.(*SrpAuthPlugin)
		if !ok {
			continue
		}
		require.Nil(t, srp.ClientPublic, srp.Name())
		require.Nil(t, srp.ClientSecret, srp.Name())
	}
}

func TestSetCurrentPluginGeneratesFallbackSrpKeysOnce(t *testing.T) {
	m, err := NewAuthManager(PluginConfig{User: "user", Password: "secret"}, nil)
	require.NoError(t, err)
	require.NotNil(t, m.BeginHandshake())

	first := m.plugins[0].(*SrpAuthPlugin)
	firstPublic := first.ClientPublic
	firstSecret := first.ClientSecret
	_, err = m.SetCurrentPlugin("Srp256")
	require.NoError(t, err)
	require.Same(t, firstPublic, first.ClientPublic)
	require.Same(t, firstSecret, first.ClientSecret)

	fallback := srpPluginByName(t, m, "Srp")
	require.Nil(t, fallback.ClientPublic)
	require.Nil(t, fallback.ClientSecret)

	selected, err := m.SetCurrentPlugin("Srp")
	require.NoError(t, err)
	fallback = selected.(*SrpAuthPlugin)
	require.Nil(t, fallback.ClientPublic)
	require.Nil(t, fallback.ClientSecret)

	_, err = m.HandleServerChallenge("Srp", nil)
	require.NoError(t, err)
	require.NotNil(t, fallback.ClientPublic)
	require.NotNil(t, fallback.ClientSecret)
	generatedPublic := fallback.ClientPublic
	generatedSecret := fallback.ClientSecret

	_, err = m.HandleServerChallenge("Srp", nil)
	require.NoError(t, err)
	require.Same(t, generatedPublic, fallback.ClientPublic)
	require.Same(t, generatedSecret, fallback.ClientSecret)

	_, err = m.SetCurrentPlugin("Srp")
	require.NoError(t, err)
	require.Same(t, generatedPublic, fallback.ClientPublic)
	require.Same(t, generatedSecret, fallback.ClientSecret)
}

func TestRestrictToServerPluginsGeneratesFallbackSrpKeysOnHandleServerData(t *testing.T) {
	m, err := NewAuthManager(PluginConfig{User: "user", Password: "secret"}, nil)
	require.NoError(t, err)
	require.NotNil(t, m.BeginHandshake())

	fallback := srpPluginByName(t, m, "Srp")
	require.Nil(t, fallback.ClientPublic)
	require.Nil(t, fallback.ClientSecret)

	require.NoError(t, m.RestrictToServerPlugins([]byte{2, 3, 'S', 'r', 'p'}))
	require.Equal(t, "Srp", m.GetCurrentPlugin().Name())
	require.Equal(t, fallback, m.GetCurrentPlugin())
	require.Nil(t, fallback.ClientPublic)
	require.Nil(t, fallback.ClientSecret)

	_, err = m.HandleServerChallenge("Srp", nil)
	require.NoError(t, err)
	require.NotNil(t, fallback.ClientPublic)
	require.NotNil(t, fallback.ClientSecret)
}

func TestNewSrp256AuthPluginDefersKeyGeneration(t *testing.T) {
	plugin := NewSrp256AuthPlugin()
	require.Nil(t, plugin.ClientPublic)
	require.Nil(t, plugin.ClientSecret)

	require.NotEmpty(t, plugin.InitialClientData())
	require.NotNil(t, plugin.ClientPublic)
	require.NotNil(t, plugin.ClientSecret)
}

func TestNewAuthManagerAppliesConstructorOptionsToFallbackPluginWithoutGeneratingKeys(t *testing.T) {
	called := false
	conf := PluginConfig{
		User:     "user",
		Password: "secret",
		ConstructorOptions: map[string][]ConstructorOption{
			"Srp": {
				func(pl AuthPlugin) error {
					called = true
					return nil
				},
			},
		},
	}

	m, err := NewAuthManager(conf, nil)
	require.NoError(t, err)
	require.True(t, called)

	fallback := srpPluginByName(t, m, "Srp")
	require.Nil(t, fallback.ClientPublic)
	require.Nil(t, fallback.ClientSecret)
}

func srpPluginByName(t *testing.T, m *AuthManager, name string) *SrpAuthPlugin {
	t.Helper()
	for _, plugin := range m.plugins {
		if plugin.Name() == name {
			srp, ok := plugin.(*SrpAuthPlugin)
			require.True(t, ok)
			return srp
		}
	}
	t.Fatalf("plugin %s not found", name)
	return nil
}
