//go:build !plugins

package instance

import "net/http"

type pluginSet struct{}

func newPluginSet(runtimeHost) pluginSet                                       { return pluginSet{} }
func (pluginSet) initialize(*Runtime)                                          {}
func (pluginSet) start(*Runtime)                                               {}
func (pluginSet) stop()                                                        {}
func (*Manager) servePlugins(w http.ResponseWriter, r *http.Request, _ string) { http.NotFound(w, r) }
