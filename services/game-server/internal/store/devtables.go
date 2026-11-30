package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// devtables.go: the event table and the three live-game index tables, created
// on a local DynamoDB (DynamoDB Local) for tests and the e2e server. It is NOT
// how production tables are made: those come from IaC (#228), and New only
// checks that they exist.

// TableCreator is the one DynamoDB call EnsureTables needs.
type TableCreator interface {
	CreateTable(ctx context.Context, in *dynamodb.CreateTableInput, opts ...func(*dynamodb.Options)) (*dynamodb.CreateTableOutput, error)
}

type tableDef struct {
	name, pk string
	pkType   ddbtypes.ScalarAttributeType
	sk       string
	skType   ddbtypes.ScalarAttributeType
}

// allTables mirrors the IaC definitions: the event table (ADR-16) and the three
// live-game index tables (GS-8 §4.3).
var allTables = []tableDef{
	{tableName, "stream_id", ddbtypes.ScalarAttributeTypeS, "seq", ddbtypes.ScalarAttributeTypeN},
	{"user_live_games", "user_id", ddbtypes.ScalarAttributeTypeS, "game_id", ddbtypes.ScalarAttributeTypeS},
	{"live_games", "shard", ddbtypes.ScalarAttributeTypeN, "game_id", ddbtypes.ScalarAttributeTypeS},
	{"user_recent_games", "user_id", ddbtypes.ScalarAttributeTypeS, "game_id", ddbtypes.ScalarAttributeTypeS},
}

func createTable(ctx context.Context, db TableCreator, d tableDef) error {
	_, err := db.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:   aws.String(d.name),
		BillingMode: ddbtypes.BillingModePayPerRequest,
		AttributeDefinitions: []ddbtypes.AttributeDefinition{
			{AttributeName: aws.String(d.pk), AttributeType: d.pkType},
			{AttributeName: aws.String(d.sk), AttributeType: d.skType},
		},
		KeySchema: []ddbtypes.KeySchemaElement{
			{AttributeName: aws.String(d.pk), KeyType: ddbtypes.KeyTypeHash},
			{AttributeName: aws.String(d.sk), KeyType: ddbtypes.KeyTypeRange},
		},
	})
	return err
}

// EnsureTables creates every table the store needs, leaving any that already
// exist alone, so a restart over the same local DynamoDB keeps its data.
func EnsureTables(ctx context.Context, db TableCreator) error {
	for _, d := range allTables {
		if err := createTable(ctx, db, d); err != nil {
			var inUse *ddbtypes.ResourceInUseException
			if !errors.As(err, &inUse) {
				return fmt.Errorf("store: create table %s: %w", d.name, err)
			}
		}
	}
	return nil
}
