package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/spf13/cobra"
)

func directChatClient(cmd *cobra.Command, listen string, settings gateway.Runtime) (*conversation, error) {
	address, err := netip.ParseAddrPort(listen)
	if err != nil || !address.Addr().IsLoopback() || address.Addr().Zone() != "" || address.Port() == 0 {
		return nil, errors.New("--listen requires a numeric loopback IP and port")
	}

	chat := newConversation(gateway.Config{Listen: address.String(), Runtime: settings})
	chat.client.Transport = &http.Transport{}
	chat.out, chat.status = cmd.OutOrStdout(), cmd.ErrOrStderr()
	chat.token, err = clientToken(cmd)
	return chat, err
}

func webChatCommand() *cobra.Command {
	var listen string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "webchat",
		Short: "Request a single-use sign-in code for the local WebChat listener",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, name := range []string{"config", "admin-key-file", "admin-browser", "admin-passphrase", "provider-passphrase", "assistant-passphrase"} {
				if cmd.Flags().Changed(name) {
					return fmt.Errorf("--%s cannot be used with webchat", name)
				}
			}

			if timeout <= 0 {
				return errors.New("--timeout must be positive")
			}

			chat, err := directChatClient(cmd, listen, gateway.Runtime{RequestTimeout: units.Duration(timeout)})
			if err != nil {
				return err
			}

			defer chat.client.CloseIdleConnections()
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, chat.baseURL+"/webchat/code", nil)
			if err != nil {
				return err
			}

			response, err := chat.send(req)
			if err != nil {
				return err
			}

			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				return fmt.Errorf("webchat sign-in: HTTP %d", response.StatusCode)
			}

			var result struct {
				URL     string
				Code    string
				Expires time.Time `json:"expires_at"`
			}
			if json.NewDecoder(io.LimitReader(response.Body, int64(chat.settings.ReplyBytes))).Decode(&result) != nil ||
				!apikey.ValidName(result.Code) || !result.Expires.After(time.Now()) {
				return errors.New("invalid WebChat code response")
			}

			location, err := url.Parse(result.URL)
			if err != nil {
				return errors.New("invalid WebChat address")
			}

			address, err := netip.ParseAddrPort(location.Host)
			if err != nil || !address.Addr().IsLoopback() || address.Addr().Zone() != "" || address.Port() == 0 || result.URL != "http://"+address.String()+"/" {
				return errors.New("invalid WebChat address")
			}

			_, err = fmt.Fprintf(chat.out, "WebChat: %s\nOne-time code: %s\nExpires: %s\n",
				result.URL,
				result.Code,
				result.Expires.Local().Format(time.RFC3339))
			return err
		},
	}
	clientTokenFlags(cmd)
	cmd.Flags().StringVar(&listen, "listen", gateway.DefaultConfig().Listen, "Numeric loopback IP:port of the primary listener")
	cmd.Flags().DurationVar(&timeout, "timeout", gateway.RequestTimeout, "Sign-in request timeout")
	return cmd
}
