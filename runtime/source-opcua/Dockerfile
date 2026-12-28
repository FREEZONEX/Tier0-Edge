# Build on a connected development host; production only loads the result.
# Official OCI index includes both linux/amd64 and linux/arm64/v8.
FROM node:22.24.0-alpine3.25@sha256:83d923b3c7447fd998cbada9d918d67f64efc7375a104f4ce681f0e8cd496400
WORKDIR /app
COPY --chmod=0644 package.json package-lock.json ./
RUN npm ci --omit=dev --ignore-scripts && npm cache clean --force
RUN node -e 'const fs=require("node:fs"); fs.rmSync("/usr/local/lib/node_modules/npm",{recursive:true,force:true}); for (const command of ["npm","npx"]) fs.rmSync("/usr/local/bin/"+command,{force:true})'
COPY --chmod=0644 server.mjs managed-server.mjs session-pool.mjs discovery-watch.mjs sample-schema.mjs diagnostics.mjs endpoint-discovery.mjs ./
RUN mkdir -p /run/source-opcua /var/lib/source-opcua/pki \
    && chmod -R a+rX /app/node_modules \
    && chown node:node /run/source-opcua /var/lib/source-opcua/pki
USER node
ENV SOURCE_OPCUA_PKI=/var/lib/source-opcua/pki
ENV SOURCE_OPCUA_SOCKET=/run/source-opcua/runtime.sock
CMD ["node", "server.mjs"]
