FROM alpine:3.20

RUN apk add --no-cache openssh-server bash coreutils && \
    mkdir -p /run/sshd /root/.ssh && \
    chmod 700 /root/.ssh && \
    ssh-keygen -A && \
    sed -i 's/^#\?PermitRootLogin .*/PermitRootLogin yes/' /etc/ssh/sshd_config && \
    sed -i 's/^#\?PasswordAuthentication .*/PasswordAuthentication yes/' /etc/ssh/sshd_config && \
    sed -i 's/^#\?PrintMotd .*/PrintMotd no/' /etc/ssh/sshd_config && \
    echo 'root:testpass' | chpasswd && \
    printf 'export TERM=dumb\nPS1="$ "\nPROMPT="$ "\nRPROMPT=""\n' >> /root/.profile && \
    touch /root/.hushlogin && \
    rm -rf /var/cache/apk/*

EXPOSE 22

ENTRYPOINT ["/usr/sbin/sshd", "-D", "-e"]
