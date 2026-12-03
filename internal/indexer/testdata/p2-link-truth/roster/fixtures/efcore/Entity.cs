using System.ComponentModel.DataAnnotations.Schema;
namespace Sample {
    [Table("old_widgets", Schema = "p2")]
    public class Widget { public int Id { get; set; } }
    public class Other { public int Id { get; set; } }
}
