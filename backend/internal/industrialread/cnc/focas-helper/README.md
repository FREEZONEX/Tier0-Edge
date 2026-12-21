Build reader.c with the licensed FANUC headers and matching library for your controller and ABI. On Linux, for example, use `cc -O2 -I"$FOCAS_INCLUDE" reader.c -L"$FOCAS_LIB" -lfwlib32 -o tier0-focas-reader` with the vendor library name for that installation. Configure `TIER0_FOCAS_READER` as the absolute installed executable path. The Source input cannot set the executable, library or operation. Each invocation obtains one controller handle and releases it before exit. The worker and SDK binaries are supplied by the deployment. Status and program number use `cnc_statinfo` and `cnc_rdprgnum`. Declared common macro variables 500–999 use `cnc_rdmacro` and `cnc_wrmacro`. A Stream can write a macro only if that point is configured as writable. Check series and program-number width against the installed headers.

## Enterprise container packaging

Build the helper for the target Linux architecture using the licensed SDK. A bundle has a fixed layout under a private build context: `bin/tier0-focas-reader` and `lib/`. Include all permitted runtime dependencies of the executable and SDK. The standard Source runtime uses a scratch filesystem. For a dynamic Linux/amd64 build, copy the matching ELF loader into `lib/`, link with `-Wl,--dynamic-linker=/opt/tier0/focas/lib/ld-linux-x86-64.so.2`, and check both the interpreter and NEEDED entries with `readelf -l -d`. An ABI-compatible static build also works. Do not place the licensed bundle in the repository.

```sh
docker buildx build --platform linux/amd64 \
  --build-arg SOURCE_RUNTIME_IMAGE="$SOURCE_RUNTIME_IMAGE" \
  --build-context focas-bundle="$LICENSED_BUNDLE_DIR" \
  -f runtime/source-runtime/Dockerfile.focas -t "$PRIVATE_SOURCE_RUNTIME_IMAGE" .
```

Use the resulting private image digest for the existing source-runtime image-lock entry. The helper runs as the Source runtime user, in the backend Pod. The executor only receives the result of the declared operation. Validate enabled operations against the licensed controller before deployment.
