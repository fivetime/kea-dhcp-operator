"""Exercise DHCP leases on the isolated Podman bridge only."""
import json
import socket
import sys
from pathlib import Path

from scapy.layers.dhcp import BOOTP, DHCP
from scapy.layers.dhcp6 import (
    DHCP6_RelayForward, DHCP6_RelayReply, DHCP6OptRelayMsg,
    DHCP6_Solicit, DHCP6_Request, DHCP6_Renew, DHCP6_Rebind,
    DHCP6OptClientId, DHCP6OptServerId, DHCP6OptIA_NA,
    DHCP6OptIAAddress, DUID_LL,
)

v4, v6, phase = sys.argv[1:]
state = Path("/tmp/leases.json")
leases = json.loads(state.read_text()) if phase != "initial" and state.exists() else {}


retries = 0


def exchange(sock, packet, dest):
    global retries
    for attempt in range(10 if phase == "db-recovered" else 1):
        sock.sendto(bytes(packet), dest)
        try:
            return sock.recv(8192)
        except TimeoutError:
            retries += 1
            if attempt == 9 or phase != "db-recovered":
                raise


def ipv4(client, action):
    key = f"v4-{client}"
    mac = bytes([2, 0, 0, 0, 0, client])
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
        sock.settimeout(4)
        sock.bind(("", 67))
        sock.connect((v4, 67))
        relay = sock.getsockname()[0]

        def send(kind, ciaddr, options):
            msg = BOOTP(op=1, hops=1, giaddr=relay, ciaddr=ciaddr, chaddr=mac,
                        xid=0x120000+client) / DHCP(options=[
                            ("message-type", kind), *options, "end"])
            reply = BOOTP(exchange(sock, msg, (v4, 67)))
            opts = dict(x for x in reply[DHCP].options if isinstance(x, tuple))
            assert reply.xid == msg.xid and opts["message-type"] == (2 if kind == "discover" else 5)
            assert opts["lease_time"] > 0
            return reply.yiaddr, opts["server_id"]

        if action == "new":
            addr, server = send("discover", "0.0.0.0", [])
            result, _ = send("request", "0.0.0.0", [("requested_addr", addr), ("server_id", server)])
        else:
            addr = leases[key]
            result, _ = send("request", addr, [])
        assert addr == result and addr != "0.0.0.0"
        leases[key] = addr


def ipv6(client, action):
    key = f"v6-{client}"
    duid = DUID_LL(lladdr=f"02:00:00:00:00:{client:02x}")
    with socket.socket(socket.AF_INET6, socket.SOCK_DGRAM) as sock:
        sock.settimeout(4)
        sock.bind(("::", 547))
        dest = (v6, 547, 0, socket.if_nametoindex("eth0"))

        def send(kind, addr=None, server=None):
            msg = kind(trid=0x340000+client) / DHCP6OptClientId(duid=duid)
            if server:
                msg /= DHCP6OptServerId(duid=server)
            hint = [DHCP6OptIAAddress(addr=addr)] if addr else []
            msg /= DHCP6OptIA_NA(iaid=client, T1=0, T2=0, ianaopts=hint)
            packet = DHCP6_RelayForward(hopcount=0, linkaddr="2001:db8:1::1",
                                        peeraddr="fe80::123") / DHCP6OptRelayMsg(message=msg)
            reply = DHCP6_RelayReply(exchange(sock, packet, dest))[DHCP6OptRelayMsg].message
            assert reply.trid == msg.trid and reply.msgtype == (2 if kind == DHCP6_Solicit else 7)
            ia = reply[DHCP6OptIAAddress]
            assert ia.validlft > 0
            return ia.addr, reply[DHCP6OptServerId].duid

        if action == "new":
            addr, server = send(DHCP6_Solicit)
            result, server = send(DHCP6_Request, addr, server)
        else:
            addr = leases[key]
            result, server = send(DHCP6_Rebind, addr)
        assert result == addr
        renewed, _ = send(DHCP6_Renew, addr, server)
        assert renewed == addr
        leases[key] = addr


for protocol in (ipv4, ipv6):
    protocol(1, "new" if phase == "initial" else "recover")
    if phase not in ("initial","outage"):
        protocol(2, "new" if phase == "takeover" else "recover")
assert len(set(leases.values())) == len(leases)
state.write_text(json.dumps(leases))
print(json.dumps({"leases": leases, "retries": retries}))
