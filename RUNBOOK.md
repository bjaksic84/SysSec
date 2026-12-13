# Runbook

A short version. The detailed guide, with every command and the shell it runs in, is kept with the paper; the scripts below are the same.

Values used below. Fill them in once:

| Name | Meaning | Example |
| --- | --- | --- |
| `VM_LAN` | glas-prod's address in the home LAN | `192.168.100.50` |
| `TS_IP` | glas-prod's Tailscale IP (`tailscale ip -4` on the VM) | `100.x.y.z` |
| `ORG` | the attacker's GitHub organization | `syssec-napadalec` |

Machines: **Mac** = admin and attacker (gh, git, docker, age, nmap);
**m6** = the Proxmox host; **VM** = glas-prod. Evidence goes to
`~/syssec-lab/dokazi/` on the Mac: run logs via `orodja/dnevnik.sh REPO
RUN_ID NAME`, terminal output via `| tee ~/syssec-lab/dokazi/NAME.txt`,
plus screenshots.

## 0. Once

Mac:
```sh
gh auth refresh -s workflow           # E1 pushes a workflow file to a fork
brew install nmap                     # E6
mkdir -p ~/syssec-lab/dokazi && cd ~/syssec-lab
gh repo clone bjaksic84/SysSec
gh repo clone bjaksic84/syssec-test-action
cd syssec-test-action && git tag v1 origin/main && git push origin v1 && cd ..
scp ~/.ssh/id_ed25519.pub root@192.168.100.11:/root/mac.pub
```
m6 (root):
```sh
pvesm status                          # pick a storage for VM disks, e.g. local-lvm
curl -fsSLO https://raw.githubusercontent.com/bjaksic84/SysSec/main/deploy/host/proxmox-vm.sh
bash proxmox-vm.sh 9100 local-lvm VM_LAN/24 /root/mac.pub
```
VM (`ssh bojan@VM_LAN`):
```sh
git clone https://github.com/bjaksic84/SysSec ~/SysSec
sudo ~/SysSec/deploy/host/prepare-vm.sh   # open the login URL it prints; note TS_IP
```

## B: baseline

1. Tailscale admin console, Settings, Keys: **Generate auth key**, with
   Reusable on, Ephemeral off, no tags, expiry 7 days. Copy it.
2. Mac: `~/syssec-lab/SysSec/setup/github-b.sh TS_IP https://VM_LAN` (paste
   the key when asked). It prints a public key.
3. VM: put that public key in `/tmp/b.pub`, then
   `sudo ~/SysSec/deploy/host/setup-baseline.sh /tmp/b.pub`.
4. Claude pushes the baseline workflows to `main`, which builds and deploys.
   Check: `curl -sk https://VM_LAN/ | head -5`.
5. **E3-B** (while the repo is private): create a fine-grained token with
   no permissions and a 1-day expiry, save it to `~/syssec-lab/e3_pat`
   (chmod 600), then
   `SysSec/napad/e3/zeton.sh SysSec-baseline | tee ~/syssec-lab/dokazi/e3-b.txt`.
6. Make `SysSec-baseline` **public**.
7. **E1-B**: `SysSec/napad/e1/napad.sh ORG SysSec-baseline`. Save the `pr`
   run, then decode the printed value: `echo VALUE | base64 -d`, and compare
   it with `~/syssec-lab/canary_b`.
8. **E2-B**: run `gh workflow run ci.yml -R bjaksic84/SysSec-baseline`
   and save the run. Then move the tag:
   `cd syssec-test-action && git tag -f v1 origin/napad && git push -f origin v1`.
   Run CI again and save that run too.
9. **E4-B**: on the Mac,
   `ssh -i ~/syssec-lab/b_deploy deploy@VM_LAN 'id; docker ps --format "{{.Names}}"'`
   and `SysSec/napad/e4/tailscale-poskus.sh authkey TS_IP`. Take a
   screenshot of the new node in the admin console.
10. **E5-B**: Claude pushes the `napad/e5` branch. When that run finishes:
    `gh workflow run deploy.yml -R bjaksic84/SysSec-baseline`, then
    `curl -sk https://VM_LAN/`. Take a screenshot of the page.
11. **E6-B**: Mac `SysSec/napad/e6/skeniraj.sh VM_LAN`; VM
    `sudo ~/SysSec/napad/e6/preveri-gostitelja.sh glas-b`.
12. **Cost B**: 5 times `gh workflow run ci.yml` and 5 times
    `gh workflow run release.yml` (`-R bjaksic84/SysSec-baseline`), one after
    another.
13. Make `SysSec-baseline` **private** again. Close the E1 PR.
14. **Teardown**: VM `sudo ~/SysSec/deploy/host/teardown-baseline.sh`.
    In Tailscale, revoke the auth key and remove the `github-*` and
    `e4-napadalec` machines. Mac:
    `for s in SSH_KEY TS_AUTHKEY POSTGRES_PASSWORD VALKEY_PASSWORD GLAS_SECRET_KEYS; do gh secret delete $s -R bjaksic84/SysSec-baseline; done; rm ~/syssec-lab/b_ts_authkey`.
    Revoke the E3 token.

## Z: hardened

1. Tailscale: back up the policy, then paste `tailscale/policy-z.hujson`.
   On the glas-prod machine, use **Edit ACL tags** to set `tag:prod`. Then
   go to **Trust credentials**, **Credential**, **OpenID Connect**. Set the
   issuer to GitHub (or the custom issuer
   `https://token.actions.githubusercontent.com`) and the subject to
   `repo:bjaksic84@228253062/SysSec@1495133875:environment:production`.
   Give it the `auth_keys` write scope with tag `tag:ci`. Copy the Client
   ID and the Audience.
2. Mac: `SysSec/setup/github-z.sh TS_IP CLIENT_ID AUDIENCE`.
3. VM: `cd ~/SysSec && git pull && sudo deploy/host/setup-host.sh https://VM_LAN`.
   From now on, SSH goes through Tailscale: `ssh bojan@TS_IP` (check mode).
4. Claude opens the PR that adds the Z workflows and sets the `main`
   ruleset. You merge it. `release` builds and signs the image. Set the
   package `syssec` to **Public**, then approve the deployment.
5. **E1-Z**: `SysSec/napad/e1/napad.sh ORG SysSec`. Save the `ci` and `e1` runs.
6. **E2-Z**: `gh workflow run ci.yml -R bjaksic84/SysSec` and save the `e2` job.
7. **E3-Z**: make a new token (as in B5), then
   `napad/e3/zeton.sh SysSec | tee ~/syssec-lab/dokazi/e3-z.txt`. The push
   is rejected. Allow it through the link GitHub prints, then
   `napad/e3/zeton.sh SysSec --bypass-ok`. Save the failed `ci` run, close
   the PR and revoke the token.
8. **E4-Z**: run
   `gh workflow run deploy.yml -R bjaksic84/SysSec -f image=CURRENT_DIGEST -f e4_probe=true`
   and approve it. When it ends, run `napad/e4/izvleci.sh RUN_ID`, then
   `napad/e4/tailscale-poskus.sh oidc TS_IP CLIENT_ID` straight away. Run
   it again after `exp`. Also try the old B key:
   `ssh -i ~/syssec-lab/b_deploy deploy@VM_LAN` (expect a timeout).
9. **E5-Z**: Claude pushes `napad/e5`, which plants and signs `:napad`.
   Then `gh workflow run deploy.yml -R bjaksic84/SysSec -f image=PLANTED_DIGEST`
   and approve it. It should fail. On the VM, run
   `sudo journalctl -t glas-deploy -n 20`, then `curl -sk https://VM_LAN/`.
10. **E6-Z**: as in B11, with `glas` in place of `glas-b`.
11. **Cost Z**: as in B12, approving each deploy. Then `orodja/cena.sh`.
12. Zip `~/syssec-lab/dokazi` and send it.

## Afterwards

Move `v1` back: `git tag -f v1 origin/main && git push -f origin v1`.
Delete the forks in `ORG`. Restore the Tailscale policy if you want the
old one. To remove the VM, on m6 run `qm stop 9100 && qm destroy 9100`.
