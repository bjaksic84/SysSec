# E5: the planted image. It answers on 8080, where nginx expects Glas, with
# one page that says it was planted. It does nothing else.
FROM busybox:stable@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662
COPY index.html /www/index.html
EXPOSE 8080
ENTRYPOINT ["/bin/sh", "-c", "exec httpd -f -p 8080 -h /www"]
