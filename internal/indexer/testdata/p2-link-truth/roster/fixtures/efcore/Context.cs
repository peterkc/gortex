using Microsoft.EntityFrameworkCore;
namespace Sample {
    public class P2Context : DbContext {
        protected override void OnModelCreating(ModelBuilder modelBuilder) {
            modelBuilder.Entity<Widget>().ToTable("widgets", "p2");
        }
    }
}
