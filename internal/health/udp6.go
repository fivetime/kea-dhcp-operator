package health

// RequireDHCP6Socket extends the existing status check without changing its authentication.
func RequireDHCP6Socket(cmd []string) []string {
	cmd[2] += "\n" + `while read -r slot local remote state rest; do
  case "$local:$state" in *:0223:07) exit 0;; esac
done < /proc/net/udp6
echo 'SocketsNotReady: UDP6 port 547 not bound'
exit 1`
	return cmd
}
