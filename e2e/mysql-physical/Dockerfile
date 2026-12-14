# A MySQL host for the physical backup end-to-end test. It carries the server,
# the matching XtraBackup release and an SSH server, because that is where dmsx
# runs xtrabackup: on the host that holds the data files, not on the machine
# that runs dmsx.
FROM mysql:8.4

USER root

# The repositories that ship in this image point at yum.oracle.com, which is
# far too slow to fetch package metadata from here, so they are replaced with
# mirrors of the same EL9 content. Both mirrors carry repodata, so dnf resolves
# the whole dependency set without a second source. gpgcheck is off because
# this image only ever runs inside the test; it is not a deliverable.
RUN rm -f /etc/yum.repos.d/*.repo \
 && printf '%s\n' \
      '[almalinux-baseos]' \
      'name = AlmaLinux 9 BaseOS' \
      'baseurl = https://mirrors.aliyun.com/almalinux/9/BaseOS/$basearch/os/' \
      'enabled = 1' \
      'gpgcheck = 0' \
      '[almalinux-appstream]' \
      'name = AlmaLinux 9 AppStream' \
      'baseurl = https://mirrors.aliyun.com/almalinux/9/AppStream/$basearch/os/' \
      'enabled = 1' \
      'gpgcheck = 0' \
      '[percona-pxb84]' \
      'name = Percona XtraBackup 8.4' \
      'baseurl = https://mirrors.cloud.tencent.com/percona/pxb-84-lts/yum/release/9/RPMS/$basearch/' \
      'enabled = 1' \
      'gpgcheck = 0' \
      > /etc/yum.repos.d/e2e.repo \
 && microdnf install -y openssh-server percona-xtrabackup-84 \
 && microdnf clean all \
 && ssh-keygen -A \
 && mkdir -p /var/run/sshd /root/.ssh \
 && chmod 700 /root/.ssh

COPY entrypoint.sh /usr/local/bin/dmsx-e2e-entrypoint
RUN chmod 0755 /usr/local/bin/dmsx-e2e-entrypoint

EXPOSE 22

ENTRYPOINT ["/usr/local/bin/dmsx-e2e-entrypoint"]
CMD ["mysqld"]
