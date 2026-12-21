/* Build against the licensed SDK installed for the target controller series. */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <limits.h>
#if defined(_WIN32)
#include <windows.h>
#endif
#ifndef TIER0_FOCAS_HEADER
#define TIER0_FOCAS_HEADER "fwlib32.h"
#endif
#include TIER0_FOCAS_HEADER
static int number(const char *s, long min, long max, long *out) {
    char *end;
    if (!*s) return 0;
    long n = strtol(s,&end,10);
    if (*end || n < min || n > max) return 0;
    *out=n;return 1;
}
int main(int argc, char **argv) {
    if (argc != 4 && argc != 6) return 2;
    long macro=0,mantissa=0,decimals=0;
    int is_macro=strncmp(argv[3],"macro:",6)==0;
    if(is_macro && (strlen(argv[3])!=9 || !number(argv[3]+6,500,999,&macro)))return 2;
    if(argc==6 && (!is_macro || !number(argv[4],-999999999,999999999,&mantissa) || !number(argv[5],-128,127,&decimals)))return 2;
    char *end = NULL;
    long port = strtol(argv[2], &end, 10);
    if (!end || *end || port < 1 || port > 65535) return 2;
    unsigned short handle = 0;
    short result = cnc_allclibhndl3(argv[1], (unsigned short)port, 4, &handle);
    if (result != EW_OK) return 3;
    if (strcmp(argv[3], "status") == 0) {
        ODBST data = {0};
        result = cnc_statinfo(handle, &data);
        if (result == EW_OK)
            printf("{\"aut\":%d,\"run\":%d,\"motion\":%d,\"emergency\":%d,\"alarm\":%d}\n",
                data.aut, data.run, data.motion, data.emergency, data.alarm);
    } else if (strcmp(argv[3], "program") == 0) {
        ODBPRO data = {0};
        result = cnc_rdprgnum(handle, &data);
        if (result == EW_OK)
            printf("{\"current\":%ld,\"main\":%ld}\n", (long)data.data, (long)data.mdata);
    } else if(is_macro) {
        if(argc==6) {
            result=cnc_wrmacro(handle,(short)macro,10,mantissa,(short)decimals);
            if(result==EW_OK) printf("{\"mantissa\":%ld,\"decimals\":%ld}\n",mantissa,decimals);
        } else {
            ODBM data={0};
            result=cnc_rdmacro(handle,(short)macro,10,&data);
            if(result==EW_OK) printf("{\"mantissa\":%ld,\"decimals\":%d}\n",(long)data.mcr_val,(int)data.dec_val);
        }
    } else {
        cnc_freelibhndl(handle);
        return 2;
    }
    cnc_freelibhndl(handle);
    return result == EW_OK ? 0 : 4;
}
