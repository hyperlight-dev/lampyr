# The helper image fiberd-k8s-controller's helperImage names: the grant
# Pod's init container copies /fiberd-helper/helper into a shared emptyDir,
# and fiberd runs it with -hyperlight-helper. There is no
# /fiberd-helper/guest, because each template's snapshot carries its guest
# kernel. The base is fiberd's proc base, so the init container has a shell
# and cp, and the binary runs against the glibc it will run on.
FROM debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c

COPY --chmod=0755 build/hluk-helper /fiberd-helper/helper
