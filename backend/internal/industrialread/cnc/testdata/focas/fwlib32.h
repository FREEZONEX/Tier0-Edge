/* Synthetic test interface. Build the delivered executable with the real SDK for deployment. */
#define EW_OK 0
typedef struct { short aut, run, motion, emergency, alarm; } ODBST;
typedef struct { long data, mdata; } ODBPRO;
static short cnc_allclibhndl3(const char *host,unsigned short port,long timeout,unsigned short *handle) {
    const char *expected = getenv("TIER0_NATIVE_FIXTURE_IP");
    if (strcmp(host,expected ? expected : "127.0.0.1") || port != 8193 || timeout <= 0) return -1;
    *handle=31;return EW_OK;
}
static short cnc_statinfo(unsigned short h,ODBST *s) {
    if(h!=31 || getenv("TIER0_FIXTURE_FAIL"))return -2;
    s->run=3;s->motion=1;return EW_OK;
}
static short cnc_rdprgnum(unsigned short h,ODBPRO *p) {
    if(h!=31 || getenv("TIER0_FIXTURE_FAIL"))return -2;
    p->data=9007;p->mdata=7001;return EW_OK;
}
static short cnc_freelibhndl(unsigned short h) {
    const char *marker=getenv("TIER0_FIXTURE_RELEASE"); if(!marker || h!=31)return -1;
    FILE *f=fopen(marker,"a");if(!f)return -1;fputs("released\n",f);fclose(f);return EW_OK;
}

typedef struct {short datano,dummy; long mcr_val; short dec_val;} ODBM;
static short cnc_rdmacro(unsigned short handle, short num, short len, ODBM *out) {
    const char *path=getenv("TIER0_FIXTURE_MACRO"); if(!path || handle!=31 || len!=10)return -1;
    FILE *f=fopen(path,"r"); int n=0,d=0;long m=0;if(!f)return -1;
    int found=fscanf(f,"%d %ld %d",&n,&m,&d);fclose(f);if(found!=3 || n!=num)return -1;
    out->mcr_val=m;out->dec_val=(short)d;return EW_OK;
}
static short cnc_wrmacro(unsigned short handle,short num,short len,long m,short d) {
    const char *path=getenv("TIER0_FIXTURE_MACRO");if(!path || handle!=31 || len!=10)return -1;
    FILE *f=fopen(path,"w");if(!f)return -1;fprintf(f,"%d %ld %d",num,m,d);return fclose(f)==0?EW_OK:-1;
}
