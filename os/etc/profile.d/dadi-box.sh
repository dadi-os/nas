# Interactive login shells (ssh, the tty1 console) start in the box tree; scp, sftp, git over ssh and other
# non-interactive sessions keep the account's own home.
case $- in
*i*) [ -d /var/home/box ] && [ "$PWD" = "$HOME" ] && cd /var/home/box ;;
esac
