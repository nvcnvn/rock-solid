#include <linux/io_uring.h>
#include <sys/syscall.h>
#include <sys/mman.h>
#include <unistd.h>
#include <fcntl.h>
#include <string.h>
#include <stdio.h>
#include <stdlib.h>
int main(int c,char**v){int fd=open(v[1],O_RDWR);struct io_uring_params p;memset(&p,0,sizeof p);int r=syscall(SYS_io_uring_setup,4,&p);if(r<0){perror("setup");return 1;}
size_t n=p.sq_off.array+p.sq_entries*4,m=p.cq_off.cqes+p.cq_entries*sizeof(struct io_uring_cqe);if(m>n)n=m;
char*q=mmap(0,n,3,MAP_SHARED,r,IORING_OFF_SQ_RING);struct io_uring_sqe*s=mmap(0,p.sq_entries*sizeof*s,3,MAP_SHARED,r,IORING_OFF_SQES);
for(int i=0;i<2;i++){memset(s,0,sizeof*s);s->opcode=IORING_OP_FSYNC;s->fd=fd;*(unsigned*)(q+p.sq_off.array+4*(*(unsigned*)(q+p.sq_off.tail)&(p.sq_entries-1)))=0;__atomic_add_fetch((unsigned*)(q+p.sq_off.tail),1,__ATOMIC_RELEASE);
syscall(SYS_io_uring_enter,r,1,1,IORING_ENTER_GETEVENTS,0,0);struct io_uring_cqe*e=(void*)(q+p.cq_off.cqes);unsigned*h=(unsigned*)(q+p.cq_off.head);printf("%d ",e[*h&(p.cq_entries-1)].res);__atomic_add_fetch(h,1,__ATOMIC_RELEASE);}
puts("");}
