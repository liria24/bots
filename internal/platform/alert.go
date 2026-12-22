package platform

// AlertSink decouples modules that emit operational alerts (e.g. vrc-items) from the dispatcher implementation.
type AlertSink interface {
	EnqueueSystemAlert(source, severity, title, body string) (string, error)
}
