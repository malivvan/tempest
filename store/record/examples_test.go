package record_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tempest "github.com/malivvan/tempest/store/record"
	bolt "go.etcd.io/bbolt"
)

var examplebbolts []*bolt.DB

func TestMain(m *testing.M) {
	code := m.Run()
	for _, bdb := range examplebbolts {
		if err := bdb.Close(); err != nil {
			log.Println("close error:", err)
		}
	}
	os.Exit(code)
}

func ExampleOpen() {
	dir, err := os.MkdirTemp(os.TempDir(), "tempest")
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Println("remove temporary directory:", err)
		}
	}()

	ctx := context.Background()

	bdb, err := bolt.Open(filepath.Join(dir, "tempest.db"), 0600, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := bdb.Close(); err != nil {
			log.Println("close error:", err)
		}
	}()

	db, err := tempest.Open(ctx, bdb, tempest.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			log.Println("close error:", err)
		}
	}()

	fmt.Println("opened successfully")

	// Output:
	// opened successfully
}

func ExampleStore_Save() {
	dir, err := os.MkdirTemp(os.TempDir(), "tempest")
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Println("remove temporary directory:", err)
		}
	}()

	ctx := context.Background()

	type User struct {
		ID        int    `tempest:"id,increment"` // the increment tag will auto-increment integer IDs without existing values.
		Group     string `tempest:"index"`
		Email     string `tempest:"unique"`
		Name      string
		Age       int       `tempest:"index"`
		CreatedAt time.Time `tempest:"index"`
	}

	// Open the underlying bbolt database, then wrap it with a codec. JSON is
	// the default; passing it explicitly documents the parameter.
	bdb, err := bolt.Open(filepath.Join(dir, "tempest.db"), 0600, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := bdb.Close(); err != nil {
			log.Println("close error:", err)
		}
	}()

	db, err := tempest.Open(ctx, bdb, tempest.Config{Codec: tempest.JSONCodec})
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			log.Println("close error:", err)
		}
	}()

	user := User{
		Group:     "staff",
		Email:     "john@provider.com",
		Name:      "John",
		Age:       21,
		CreatedAt: time.Now(),
	}

	err = db.Save(ctx, &user)

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(user.ID)

	user2 := user
	user2.ID = 0

	// Save will fail because of the unique constraint on Email
	err = db.Save(ctx, &user2)
	fmt.Println(err)

	// Output:
	// 1
	// tempest save: already exists
}

func ExampleStore_One() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var user User

	err := db.One(ctx, "Email", "john@provider.com", &user)

	if err != nil {
		log.Fatal(err)
	}

	// also works on unindexed fields
	err = db.One(ctx, "Name", "John", &user)

	if err != nil {
		log.Fatal(err)
	}

	err = db.One(ctx, "Name", "Jack", &user)
	fmt.Println(err)

	// Output:
	// tempest one: not found
}

func ExampleStore_Find() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var users []User
	err := db.Find(ctx, "Group", "staff", &users)

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Found", len(users))

	// Output:
	// Found 3
}

func ExampleStore_All() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var users []User
	err := db.All(ctx, &users)

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Found", len(users))

	// Output:
	// Found 3
}

func ExampleStore_AllByIndex() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var users []User
	err := db.AllByIndex(ctx, "CreatedAt", &users)

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Found", len(users))

	// Output:
	// Found 3
}

func ExampleStore_Range() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var users []User
	err := db.Range(ctx, "Age", 21, 22, &users)

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Found", len(users))

	// Output:
	// Found 2
}

func ExampleLimit() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var users []User
	err := db.All(ctx, &users, tempest.Limit(2))

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Found", len(users))

	// Output:
	// Found 2
}

func ExampleSkip() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var users []User
	err := db.All(ctx, &users, tempest.Skip(1))

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Found", len(users))

	// Output:
	// Found 2
}

func ExampleOpen_existingDB() {
	dir, err := os.MkdirTemp(os.TempDir(), "tempest")
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Println("remove temporary directory:", err)
		}
	}()

	ctx := context.Background()

	bDB, err := bolt.Open(filepath.Join(dir, "bolt.db"), 0600, &bolt.Options{Timeout: 10 * time.Second})
	if err != nil {
		log.Fatal(err)
	}

	db, err := tempest.Open(ctx, bDB, tempest.Config{})
	if err != nil {
		if closeErr := bDB.Close(); closeErr != nil {
			log.Println("native close after open failure:", closeErr)
		}
		log.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			log.Println("tempest close error:", err)
		}
		if err := bDB.Close(); err != nil {
			log.Println("native close error:", err)
		}
	}()

	err = db.Save(ctx, &User{ID: 10})
	if err != nil {
		log.Fatal(err)
	}

	var user User
	err = db.One(ctx, "ID", 10, &user)
	fmt.Println(err)

	// Output:
	// <nil>
}

func ExampleStore_DeleteStruct() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var user User

	err := db.One(ctx, "ID", 1, &user)

	if err != nil {
		log.Fatal(err)
	}

	err = db.DeleteStruct(ctx, &user)
	fmt.Println(err)

	// Output:
	// <nil>
}

func ExampleStore_WriteTransaction() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	// both start out with a balance of 10000 cents
	var account1, account2 Account

	err := db.WriteTransaction(ctx, func(tx tempest.Node) error {
		err := tx.One(ctx, "ID", 1, &account1)
		if err != nil {
			return err
		}

		err = tx.One(ctx, "ID", 2, &account2)
		if err != nil {
			return err
		}

		account1.Amount -= 1000
		account2.Amount += 1000

		err = tx.Save(ctx, &account1)
		if err != nil {
			return err
		}

		err = tx.Save(ctx, &account2)
		if err != nil {
			return err
		}

		return nil
	})

	if err != nil {
		log.Fatal(err)
	}

	var account1Reloaded, account2Reloaded Account

	err = db.One(ctx, "ID", 1, &account1Reloaded)

	if err != nil {
		log.Fatal(err)
	}

	err = db.One(ctx, "ID", 2, &account2Reloaded)

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Amount in account 1:", account1Reloaded.Amount)
	fmt.Println("Amount in account 2:", account2Reloaded.Amount)

	// Output:
	// Amount in account 1: 9000
	// Amount in account 2: 11000
}

func ExampleStore_ReadTransaction() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var u User
	// ReadTransaction executes the callback in a managed read-only transaction.
	err := db.ReadTransaction(ctx, func(tx tempest.Node) error {
		return tx.One(ctx, "ID", 1, &u)
	})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(u.Name)

	// Output:
	// John
}

func Example_errorsIs() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var user User
	err := db.One(ctx, "Name", "Nobody", &user)
	// Classify errors with errors.Is, never with direct equality.
	if errors.Is(err, tempest.ErrNotFound) {
		fmt.Println("not found")
	}

	err = db.One(ctx, "ID", 1, &user)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(user.ID, user.Name)

	// Output:
	// not found
	// 1 John
}

func ExampleStore_From() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	// Create some sub buckets to partition the data.
	privateNotes := db.From("notes", "private")
	workNotes := db.From("notes", "work")

	err := privateNotes.Save(ctx, &Note{ID: "private1", Text: "This is some private text."})

	if err != nil {
		log.Fatal(err)
	}

	err = workNotes.Save(ctx, &Note{ID: "work1", Text: "Work related."})

	if err != nil {
		log.Fatal(err)
	}

	var privateNote, workNote, personalNote Note

	err = privateNotes.One(ctx, "ID", "work1", &workNote)

	// Not found: Wrong bucket.
	fmt.Println(err)

	err = workNotes.One(ctx, "ID", "work1", &workNote)

	if err != nil {
		log.Fatal(err)
	}

	err = privateNotes.One(ctx, "ID", "private1", &privateNote)

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(workNote.Text)
	fmt.Println(privateNote.Text)

	// These can be nested further if needed:
	personalNotes := privateNotes.From("personal")
	err = personalNotes.Save(ctx, &Note{ID: "personal1", Text: "This is some very personal text."})

	if err != nil {
		log.Fatal(err)
	}

	err = personalNotes.One(ctx, "ID", "personal1", &personalNote)

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(personalNote.Text)

	// Output:
	// tempest one: not found
	// Work related.
	// This is some private text.
	// This is some very personal text.
}

func ExampleStore_Drop() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	var user User

	err := db.One(ctx, "Email", "john@provider.com", &user)

	if err != nil {
		log.Fatal(err)
	}

	err = db.Drop(ctx, "User")
	if err != nil {
		log.Fatal(err)
	}

	// One only works for indexed fields.
	err = db.One(ctx, "Email", "john@provider.com", &user)
	fmt.Println(err)

	// Output:
	// tempest one: not found
}

func ExampleNode_PrefixScan() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	// The PrefixScan method is available on both Store and Node.
	// This example shows the usage on Node.
	// The Node notes will be the top-level bucket.
	notes := db.From("notes")

	// Partition the notes in one bucket per month.
	for i := 2014; i <= 2016; i++ {
		for j := 1; j <= 12; j++ {
			bucket := notes.From(fmt.Sprintf("%d%02d", i, j))
			numNotes := 2

			// Add some variation.
			if j%3 == 0 {
				numNotes = 3
			}

			for k := 0; k < numNotes; k++ {
				noteID := fmt.Sprintf("%d-%d", j, k)
				if err := bucket.Save(ctx, &Note{ID: noteID, Text: fmt.Sprintf("Note %s", noteID)}); err != nil {
					log.Fatal(err)
				}
			}
		}
	}

	// There are now three years worth of notes. Let's look at 2016:
	nodes, err := notes.PrefixScan(ctx, "2016")
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Note buckets in 2016:", len(nodes))

	marchNodes, err := notes.PrefixScan(ctx, "201603")
	if err != nil {
		log.Fatal(err)
	}
	march := marchNodes[0]

	// The two below points to the same bucket:
	fmt.Println("Bucket", march.Bucket()[1])
	fmt.Println("Bucket", nodes[2].Bucket()[1])

	count, err := march.Count(ctx, &Note{})

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Notes in March:", count)

	// Output:
	//Note buckets in 2016: 12
	//Bucket 201603
	//Bucket 201603
	//Notes in March: 3

}

func ExampleNode_RangeScan() {
	dir, db := prepareDB()
	defer os.RemoveAll(dir)
	defer db.Close()

	ctx := context.Background()

	// The RangeScan method is available on both Store and Node.
	// This example shows the usage on Node.
	// The Node notes will be the top-level bucket.
	notes := db.From("notes")

	// Partition the notes in one bucket per month.
	for i := 2013; i <= 2016; i++ {
		for j := 1; j <= 12; j++ {
			for k := 0; k < 3; k++ {
				// Must left-pad the month so it is sortable.
				bucket := notes.From(fmt.Sprintf("%d%02d", i, j))
				noteID := fmt.Sprintf("%d-%d", j, k)
				if err := bucket.Save(ctx, &Note{ID: noteID, Text: fmt.Sprintf("Note %s", noteID)}); err != nil {
					log.Fatal(err)
				}
			}
		}
	}

	// There are now four years worth of notes. Let's look at first half of 2014:
	nodes, err := notes.RangeScan(ctx, "201401", "201406")
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Note buckets in first half of 2014:", len(nodes))

	notesCount, err := nodes[0].Count(ctx, &Note{})

	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("Notes in bucket:", notesCount)

	// Output:
	// Note buckets in first half of 2014: 6
	// Notes in bucket: 3
}

type User struct {
	ID        int    `tempest:"id,increment"`
	Group     string `tempest:"index"`
	Email     string `tempest:"unique"`
	Name      string
	Age       int       `tempest:"index"`
	CreatedAt time.Time `tempest:"index"`
}

type Account struct {
	ID     int   `tempest:"id,increment"`
	Amount int64 // amount in cents
}

type Note struct {
	ID   string `tempest:"id"`
	Text string
}

func prepareDB() (string, *tempest.Store) {
	dir, err := os.MkdirTemp(os.TempDir(), "tempest")
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(dir, "tempest.db"), 0600, nil)
	if err != nil {
		log.Fatal(err)
	}
	examplebbolts = append(examplebbolts, bdb)

	db, err := tempest.Open(ctx, bdb, tempest.Config{})
	if err != nil {
		log.Fatal(err)
	}

	for i, name := range []string{"John", "Eric", "Dilbert"} {
		email := strings.ToLower(name + "@provider.com")
		user := User{
			Group:     "staff",
			Email:     email,
			Name:      name,
			Age:       21 + i,
			CreatedAt: time.Now(),
		}
		err = db.Save(ctx, &user)

		if err != nil {
			log.Fatal(err)
		}
	}

	for i := int64(0); i < 10; i++ {
		account := Account{Amount: 10000}

		err = db.Save(ctx, &account)

		if err != nil {
			log.Fatal(err)
		}
	}

	return dir, db
}
