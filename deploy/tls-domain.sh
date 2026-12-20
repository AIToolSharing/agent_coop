#!/usr/bin/env bash
# Put TLS in front of the hub with a certificate from Let's Encrypt, on the nginx of this host
# (Debian layout: sites-available, sites-enabled). install.sh runs it; by hand, as root:
#   sudo /usr/local/lib/coop/tls-domain.sh <domain>
# The DNS record of <domain> must point at this host, and ports 80 and 443 must be open to
# the internet: Let's Encrypt checks the domain on port 80. Every client trusts the
# certificate, so no client pins it. The timer of certbot renews it. Safe to run again: it
# keeps a certificate that is still valid. This script accepts the terms of Let's Encrypt.
set -euo pipefail
domain=${1:?usage: tls-domain.sh <domain>}
here=$(cd "$(dirname "$0")" && pwd)
# Another program on these ports stops nginx from starting. Name it: nginx does not.
for port in 80 443; do
  other=$(ss -Hltnp "sport = :$port" | grep -v '"nginx"' || true)
  if [ -n "$other" ]; then
    printf 'port %s is in use by another program, and nginx needs it:\n%s\n' "$port" "$other" >&2
    exit 1
  fi
done
# certbot starts an nginx outside systemd when none runs.
systemctl enable --now nginx >&2
certbot certonly --nginx --non-interactive --agree-tos --register-unsafely-without-email \
  --keep-until-expiring --cert-name "$domain" -d "$domain" \
  --deploy-hook "systemctl reload nginx" >&2
live=/etc/letsencrypt/live/$domain
sed -e "s/__PORT__/443/g" -e "s/__NAME__/$domain/" \
  -e "s|__CERT__|$live/fullchain.pem|" -e "s|__KEY__|$live/privkey.pem|" \
  "$here/nginx-coop.conf" > /etc/nginx/sites-available/coop
ln -sf /etc/nginx/sites-available/coop /etc/nginx/sites-enabled/coop
nginx -t >&2
systemctl reload nginx
echo "TLS in front of the hub: https://$domain" >&2
