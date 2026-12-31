// iogenlike [-t secs] [-p procs] [-s] [-A] [-l file] [-w pct] FILE...: LTP's iogen|doio -n P -k with buffered,sync I/O, frozen at the first
// old read-back. Sequential requests of 1..128 KiB; each under an fcntl lock of its bytes: write by an O_SYNC fd, read back by another.
// -N: no locks, process i of P writes and reads back only every P-th 20 KB record from i. -a MS: one more process stats each file by path every MS.
// -o MS: one more process stats, opens and closes each file every MS. -A: readahead off (fadvise RANDOM); -W: lock the whole file; -S: no O_SYNC; -c: go on after a hit; -K KB: file size
#define _GNU_SOURCE
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <errno.h>
#include <time.h>
#include <stdint.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <sys/file.h>
#define MAXT 131072
#define MAXF 8
struct sh { long lock, seq, next[MAXF], hits, writes, reads, stop; } *sh;
static int noahead, whole, nosync, cont, wpct = 50, opener, stats, nolock; static long secs = 30, procs = 2, size[MAXF]; static char **files; static int nf;
static double now(void){struct timespec t;clock_gettime(CLOCK_MONOTONIC,&t);return t.tv_sec+t.tv_nsec/1e9;}
static void spin(void){while(__atomic_exchange_n(&sh->lock,1,__ATOMIC_ACQUIRE))usleep(1);}
static void unspin(void){__atomic_store_n(&sh->lock,0,__ATOMIC_RELEASE);}
static void lk(int fd,int type,long off,long len){if(nolock)return;struct flock l={.l_type=type,.l_whence=SEEK_SET,.l_start=whole?0:off,.l_len=whole?0:len};
	while(fcntl(fd,F_SETLKW,&l)<0)if(errno!=EINTR){perror("lock");exit(2);}}
static void fill(char*b,long off,long len,long seq){char p[33];snprintf(p,33,"%08lx:%06d:s:w:r:o:n:g:abc*",seq,getpid());
	for(long i=0;i<len;i++)b[i]=p[(off+i)%32];}
static void look(const char*how,char*g,char*w,long off,long len,long n){long i=0,bad=0,last=-1,first=-1;
	for(;i<len&&i<n;i++)if(g[i]!=w[i]){if(first<0)first=i;last=i;bad++;}
	printf("  %.6f %-16s n=%ld bad=%ld",now(),how,n,bad);
	if(bad){char o[80]={0};long a=first; memcpy(o,g+a,32);printf(" first=%ld last=%ld (pages %ld..%ld) old=\"%s\"",off+first,off+last,(off+first)/4096,(off+last)/4096,o);}
	puts("");}
static void worker(int id){unsigned s=time(0)*131+id*7919+getpid();int wf[MAXF],rf[MAXF],df[MAXF];
	char*w=aligned_alloc(4096,MAXT+8192),*g=aligned_alloc(4096,MAXT+8192),*d=aligned_alloc(4096,MAXT+8192);
	for(int i=0;i<nf;i++){wf[i]=open(files[i],O_WRONLY|(nosync?0:O_SYNC));rf[i]=open(files[i],O_RDONLY);df[i]=open(files[i],O_RDONLY|O_DIRECT); /* never closed: a close drops the process's fcntl locks of the file */
		if(wf[i]<0||rf[i]<0){perror("open");exit(2);}
		if(noahead)posix_fadvise(rf[i],0,0,POSIX_FADV_RANDOM);}
	double end=now()+secs;
	while(now()<end&&!sh->stop){int f=rand_r(&s)%nf;long len=1+rand_r(&s)%MAXT,off,seq;int wr=rand_r(&s)%100<wpct;
		spin();if(sh->next[f]+len>size[f])sh->next[f]=0;off=sh->next[f];sh->next[f]+=len;seq=++sh->seq;unspin();
		if(nolock){wr=1;len=20480;off=(rand_r(&s)%(size[f]/len/procs)*procs+id)*len;}
		if(!wr){lk(rf[f],F_RDLCK,off,len);if(pread(rf[f],g,len,off)<0){perror("read");exit(2);}lk(rf[f],F_UNLCK,off,len);__atomic_add_fetch(&sh->reads,1,5);continue;}
		lk(wf[f],F_WRLCK,off,len);fill(w,off,len,seq);double t0=now();
		long n=pwrite(wf[f],w,len,off);double t1=now();if(n!=len){printf("write %ld of %ld errno %d\n",n,len,errno);exit(2);}
		n=pread(rf[f],g,len,off);double t2=now();__atomic_add_fetch(&sh->writes,1,5);
		if(n!=len||memcmp(w,g,len)){__atomic_add_fetch(&sh->hits,1,5);if(!cont)sh->stop=1;
			struct stat st;fstat(rf[f],&st);printf("HIT pid %d ino %ld file %d off %ld len %ld seq %lx writes %ld: write %.6f..%.6f readback ..%.6f\n",getpid(),(long)st.st_ino,f,off,len,seq,sh->writes,t0,t1,t2);
			look("read back",g,w,off,len,n);
			n=pread(rf[f],g,len,off);look("again",g,w,off,len,n);
			long a=off&~4095L,e=(off+len+4095)&~4095L;n=pread(df[f],d,e-a,a);look("O_DIRECT",d+(off-a),w,off,len,n-(off-a));
			n=pread(rf[f],g,len,off);look("again",g,w,off,len,n);
			usleep(100000);n=pread(rf[f],g,len,off);look("after 0.1 s",g,w,off,len,n);
			posix_fadvise(rf[f],0,0,POSIX_FADV_DONTNEED);n=pread(rf[f],g,len,off);look("page dropped",g,w,off,len,n);fflush(stdout);}
		lk(wf[f],F_UNLCK,off,len);}
	exit(0);}
int main(int c,char**v){int o;long kb=0;while((o=getopt(c,v,"t:p:AWScw:K:o:a:N"))>0)switch(o){case't':secs=atol(optarg);break;case'p':procs=atol(optarg);break;
	case'A':noahead=1;break;case'W':whole=1;break;case'S':nosync=1;break;case'c':cont=1;break;case'w':wpct=atoi(optarg);break;case'N':nolock=1;break;case'a':stats=atoi(optarg);break;case'o':opener=atoi(optarg);break;case'K':kb=atol(optarg);break;default:return 2;}
	files=v+optind;nf=c-optind;if(nf<1||nf>MAXF)return 2;
	sh=mmap(0,4096,3,MAP_SHARED|MAP_ANONYMOUS,-1,0);
	for(int i=0;i<nf;i++){size[i]=kb?kb*1024:256000L*(1+i%2);int fd=open(files[i],O_CREAT|O_TRUNC|O_RDWR,0666);if(fd<0){perror("create");return 2;}
		char*b=calloc(1,size[i]);if(write(fd,b,size[i])!=size[i]){perror("fill");return 2;}close(fd);free(b);}
	setvbuf(stdout,0,_IOFBF,65536);
	for(int i=0;i<procs;i++)if(!fork())worker(i);
	pid_t op=0;if((opener||stats)&&!(op=fork())){double e=now()+secs;while(now()<e&&!sh->stop){for(int i=0;i<nf;i++){struct stat x;stat(files[i],&x);if(opener){int f=open(files[i],O_RDONLY);if(f>=0)close(f);}}usleep((opener?opener:stats)*1000);}exit(0);}
	int st,bad=0;while(wait(&st)>0)if(st)bad=1;
	printf("%s: %ld writes read back, %ld reads, %ld hits%s\n",files[0],sh->writes,sh->reads,sh->hits,bad?", A PROCESS FAILED":"");
	return bad?2:sh->hits?1:0;}
