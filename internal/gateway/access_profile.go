package gateway

type AccessProfile struct {
	Scopes       AccessRule     `json:"scopes,omitzero"`
	Tools        AccessRule     `json:"tools,omitzero"`
	Destinations AccessRule     `json:"destinations,omitzero"`
	Limit        *ListenerLimit `json:"limit,omitempty"`
}
