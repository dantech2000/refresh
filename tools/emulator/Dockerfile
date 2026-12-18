# The image of run.sh on a machine that is not Linux: the binary of the
# Debian package that fetch.sh verified, on Ubuntu.
# The build context is a directory that holds only that binary.
FROM ubuntu:24.04@sha256:b70dd3c4c01054b2d52f59986b17a9b070612a0a8eee1bc8a8dde885bd120e18
COPY aws-emulator /usr/bin/aws-emulator
RUN mkdir -p /home/emulator && chown 1000 /home/emulator
USER 1000
ENV HOME=/home/emulator EMULATOR_BIND_ADDRESS=0.0.0.0 EMULATOR_TELEMETRY=off
ENTRYPOINT ["aws-emulator"]
